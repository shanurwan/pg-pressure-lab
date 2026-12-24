#!/usr/bin/env bash
# Runs the drill against all four issuers at once, plus one that lists held funds
# with the wrong sign, and checks that each fails exactly where it should.
# Five issuers share one machine, so it waits 1 s for an answer and resends once:
# the same 2 s before stand-in as the defaults, with fewer accidental timeouts.
# Needs DATABASE_URL and the two binaries in bin/. SEED and OUT are optional.
set -euo pipefail
cd "$(dirname "$0")/.."
: "${DATABASE_URL:?set DATABASE_URL}"
seed=${SEED:-1} out=${OUT:-tmp}
mkdir -p "$out"
issuers=() drills=()
trap 'kill "${issuers[@]}" 2>/dev/null || true' EXIT

run() { # name port expected-failures drill-args -- issuer-args
  local name=$1 port=$2 expect=$3; shift 3
  local args=(); while [ "$1" != -- ]; do args+=("$1"); shift; done; shift
  bin/issuer -addr "127.0.0.1:$port" -schema "drill_${name//-/_}" "$@" 2>"$out/$name.issuer.log" &
  issuers+=($!)
  for _ in $(seq 50); do curl -fs "http://127.0.0.1:$port/healthz" >/dev/null && break; sleep 0.1; done
  bin/drill -url "http://127.0.0.1:$port" -name "$name" -seed "$seed" -out "$out/$name.json" \
    -expect-fail "$expect" -timeout 1s -resends 1 "${args[@]}" >"$out/$name.txt" 2>"$out/$name.log" &
  drills+=($!)
}

base=${PORT:-18080}
run none              $((base))   advice-repeated,replies-lost,originals-late -- -mode none
run tid-only          $((base+1)) shared-tid,replies-lost                     -- -mode tid-only
run skip-if-processed $((base+2)) replies-lost,originals-late                 -- -mode skip-if-processed
run final-outcome     $((base+3)) ""                                          -- -mode final-outcome
run wrong-sign        $((base+4)) balance-listing -scenario balance-listing   -- -mode final-outcome -blocked-positive

bad=0
for p in "${drills[@]}"; do wait "$p" || bad=1; done
for f in none tid-only skip-if-processed final-outcome wrong-sign; do cat "$out/$f.txt"; echo; done
if [ $bad = 1 ]; then grep -h "unexpected\|^drill:" "$out"/*.log || true; echo "matrix: not as expected"; exit 1; fi
echo "matrix: every issuer failed exactly where it should"
