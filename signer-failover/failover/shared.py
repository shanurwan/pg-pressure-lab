#!/usr/bin/env python3
"""Two validator clients with different views of the head race for the same keys through ONE Web3Signer.
usage: shared.py [keys]   (slashing protection on, then off as a control)"""
import json, os, sys
from collections import defaultdict
from concurrent.futures import ThreadPoolExecutor
from drill import GVR, HERE, P, PG, PORT, W3S, clean, psql, req, sh, wait
n = int(sys.argv[1]) if len(sys.argv) > 1 else 200; EPOCHS = range(1000, 1006); out = {}
def raw(view, pk, e):
    root = "0x" + view * 32; ck = lambda x: {"epoch": str(x), "root": "0x" + "11" * 32}
    b = {"type": "ATTESTATION", "fork_info": {"fork": {"previous_version": "0x05000000", "current_version": "0x06000000", "epoch": "0"}, "genesis_validators_root": GVR},
         "attestation": {"slot": str(e * 32), "index": "0", "beacon_block_root": root, "source": ck(e - 1), "target": ck(e)}}
    return pk, e, view, *req("a", "POST", f"/api/v1/eth2/sign/{pk}", json.dumps(b))
for prot in (True, False):
    clean(); os.makedirs(HERE + "/keys", exist_ok=True); os.makedirs(HERE + "/results", exist_ok=True)
    for f in os.listdir(HERE + "/keys"): os.remove(f"{HERE}/keys/{f}")
    for i in range(n): open(f"{HERE}/keys/k{i}.yaml", "w").write(f"type: file-raw\nkeyType: BLS\nprivateKey: '0x{i+1:064x}'\n")
    sh(f"docker network create --subnet 10.213.0.0/24 {P}-a")
    sh(f"docker run -d --name {P}-pg-a --network {P}-a -e POSTGRES_PASSWORD=x -e POSTGRES_DB=w3s {PG}")
    wait(lambda: "PostgreSQL init process complete" in sh(f"docker logs {P}-pg-a 2>&1") and psql("a", "select 1") == "1", "pg")
    psql("a", sh(f"docker run --rm --entrypoint sh {W3S} -c 'for f in /opt/web3signer/migrations/postgresql/V*.sql; do cat $f; echo; echo \\;; done'"))
    db = (f"--slashing-protection-db-url=jdbc:postgresql://{P}-pg-a:5432/w3s --slashing-protection-db-username=postgres --slashing-protection-db-password=x "
          "--slashing-protection-pruning-enabled=false") if prot else "--slashing-protection-enabled=false"
    sh(f"docker run -d --name {P}-w3s-a --network {P}-a -p 127.0.0.1:{PORT['a']}:9000 -e JAVA_OPTS=-Xmx512m -v {HERE}/keys:/keys:ro,z {W3S} "
       f"--http-listen-host=0.0.0.0 --http-host-allowlist='*' --key-store-path=/keys eth2 --network=mainnet {db}")
    wait(lambda: req("a", "GET", "/upcheck")[0] == 200, "signer", 90)
    keys = json.loads(req("a", "GET", "/api/v1/eth2/publicKeys", t=30)[1]); got = defaultdict(set); codes = defaultdict(int)
    with ThreadPoolExecutor(64) as ex:
        for e in EPOCHS:
            jobs = [ex.submit(raw, v, k, e) for k in keys for v in ("aa", "bb")]
            for j in jobs:
                pk, ep, v, st, _ = j.result(); codes[st] += 1
                if st == 200: got[pk, ep].add(v)
    out["protection_on" if prot else "protection_off"] = {"duties": n * len(EPOCHS), "signed_once": sum(len(s) == 1 for s in got.values()),
        "slashable_double_votes": sum(len(s) == 2 for s in got.values()), "http": dict(codes)}
print(json.dumps(out, indent=1)); json.dump(out, open(HERE + "/results/shared-signer.json", "w"), indent=1); clean()
