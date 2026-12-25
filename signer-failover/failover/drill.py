#!/usr/bin/env python3
"""Fail a Web3Signer site over to a Postgres replica of its slashing database and count
slashable double votes. Epochs are compressed; signing rules are Web3Signer's own.
usage: drill.py async-old-site-alive|async-old-site-dead|async-dead-watermark|
       async-healthy-crash|sync-old-site-alive|sync-old-primary-restarted [keys]"""
import json, os, subprocess as sp, sys, time, http.client
from concurrent.futures import ThreadPoolExecutor
from collections import defaultdict
W3S = os.environ.get("W3S", "consensys/web3signer:26.12.0"); PG = "postgres:17-alpine"; P = "sfd"
PORT = {"a": 19100, "b": 19101}; HERE = os.path.dirname(os.path.abspath(__file__))
GVR = "0x4b363db94e286120d76eb905340fdd4e54bfe9f06bf33ff6cf5ad27f511bfe95"
#            sync   old site after the link is cut   raise low watermark on B
SCEN = {"async-old-site-alive": (False, "alive", False), "async-old-site-dead": (False, "dead", False),
        "sync-old-site-alive": (True, "alive", False), "async-dead-watermark": (False, "dead", True),
        "async-healthy-crash": (False, "crash", False), "sync-old-primary-restarted": (True, "restart", False)}
START, CUT, FAIL, END = 1000, 1003, 1005, 1010   # A signs START..; link cut before CUT; B takes over during FAIL

def sh(c, check=True, inp=None):
    r = sp.run(c, shell=True, text=True, capture_output=True, input=inp)
    if check and r.returncode: sys.exit(f"FAILED {c}\n{r.stdout}{r.stderr}")
    return r.stdout.strip()
def psql(h, q): return sh(f'docker exec -i {P}-pg-{h} psql -U postgres -d w3s -v ON_ERROR_STOP=1 -qAt', inp=q)
def wait(f, what, t=60):
    e = time.time() + t
    while time.time() < e:
        try:
            if f(): return
        except Exception: pass
        time.sleep(.3)
    sys.exit("timeout: " + what)
def clean():
    sh(f"docker ps -aq --filter name=^{P}- | xargs -r docker rm -fv", False)
    sh(f"docker volume ls -q --filter name=^{P}- | xargs -r docker volume rm", False)
    for n in "a b link".split(): sh(f"docker network rm {P}-{n}", False)
def req(h, m, path, body=None, t=2):
    c = http.client.HTTPConnection("127.0.0.1", PORT[h], timeout=t)
    try:
        c.request(m, path, body, {"Content-Type": "application/json", "Accept": "*/*" if path == "/upcheck" else "application/json"}); r = c.getresponse()
        return r.status, r.read().decode()
    except Exception as e: return 0, type(e).__name__
    finally: c.close()
def signer(h):
    sh(f"docker run -d --name {P}-w3s-{h} --network {P}-{h} -p 127.0.0.1:{PORT[h]}:9000 -e JAVA_OPTS=-Xmx512m -v {HERE}/keys:/keys:ro,z {W3S} "
       f"--http-listen-host=0.0.0.0 --http-host-allowlist='*' --key-store-path=/keys eth2 --network=mainnet "
       f"--slashing-protection-db-url=jdbc:postgresql://{P}-pg-{h}:5432/w3s --slashing-protection-db-username=postgres "
       f"--slashing-protection-db-password=x --slashing-protection-pruning-enabled=false")
    wait(lambda: req(h, "GET", "/upcheck")[0] == 200, "signer " + h, 90)
def vote(h, pk, epoch):
    root = "0x" + ("aa" if h == "a" else "bb") * 32     # the two sites see a different head, as after a reorg or late block
    ck = lambda e: {"epoch": str(e), "root": "0x" + "11" * 32}
    b = {"type": "ATTESTATION", "fork_info": {"fork": {"previous_version": "0x05000000", "current_version": "0x06000000", "epoch": "0"},
         "genesis_validators_root": GVR}, "attestation": {"slot": str(epoch * 32), "index": "0", "beacon_block_root": root,
         "source": ck(epoch - 1), "target": ck(epoch)}}
    return pk, epoch, *req(h, "POST", f"/api/v1/eth2/sign/{pk}", json.dumps(b))

def main(name, n):
    sync, old, wm = SCEN[name]; clean(); os.makedirs(HERE + "/keys", exist_ok=True); os.makedirs(HERE + "/results", exist_ok=True)
    for f in os.listdir(HERE + "/keys"): os.remove(f"{HERE}/keys/{f}")
    for i in range(n):                                   # throwaway test keys
        open(f"{HERE}/keys/k{i}.yaml", "w").write(f"type: file-raw\nkeyType: BLS\nprivateKey: '0x{i+1:064x}'\n")
    for i, x in enumerate("a b link".split()): sh(f"docker network create --subnet 10.213.{i}.0/24 {P}-{x}")
    sh(f"docker run -d --name {P}-pg-a --network {P}-a -e POSTGRES_PASSWORD=x -e POSTGRES_DB=w3s {PG} -c wal_level=replica")
    sh(f"docker network connect {P}-link {P}-pg-a")
    wait(lambda: "PostgreSQL init process complete" in sh(f"docker logs {P}-pg-a 2>&1") and psql("a", "select 1") == "1", "pg a")
    mig = sh(f"docker run --rm --entrypoint sh {W3S} -c 'for f in /opt/web3signer/migrations/postgresql/V*.sql; do cat $f; echo; echo \\;; done'"); psql("a", mig)
    sh(f"docker exec {P}-pg-a sh -c \"echo 'host replication all all trust' >> /var/lib/postgresql/data/pg_hba.conf\""); psql("a", "select pg_reload_conf()")
    sh(f"docker run -d --name {P}-pg-b --network {P}-link --user postgres --entrypoint sh -v {P}-b:/var/lib/postgresql/data {PG} -c "
       f"\"pg_basebackup -h {P}-pg-a -U postgres -D /var/lib/postgresql/data -R -X stream -c fast && chmod 700 /var/lib/postgresql/data && exec postgres\"")
    sh(f"docker network connect {P}-b {P}-pg-b")
    wait(lambda: psql("a", "select count(*) from pg_stat_replication where state='streaming'") == "1", "replica")
    if sync:
        psql("a", "alter system set synchronous_standby_names='*'"); psql("a", "select pg_reload_conf()")
        wait(lambda: psql("a", "select sync_state from pg_stat_replication") == "sync", "sync")
    signer("a"); keys = json.loads(req("a", "GET", "/api/v1/eth2/publicKeys", t=30)[1]); assert len(keys) == n
    signed = {"a": defaultdict(set), "b": defaultdict(set)}; codes = defaultdict(lambda: defaultdict(int)); sample = {}
    ex = ThreadPoolExecutor(64)
    def rnd(h, e):
        for pk, ep, st, body in ex.map(lambda k: vote(h, k, e), keys):
            codes[h, e][st] += 1
            if st == 200: signed[h][ep].add(pk)
            else: sample.setdefault((h, st), body[:160])
    cut = FAIL if old == "restart" else CUT               # restart case: the link breaks while the failover epoch is being voted on
    for e in range(START, cut): rnd("a", e)
    wait(lambda: psql("a", "select replay_lsn=pg_current_wal_lsn() from pg_stat_replication") == "t", "caught up")
    if old != "crash": sh(f"docker network disconnect {P}-link {P}-pg-a")   # "crash": link healthy until both die together
    for e in range(cut, FAIL + 1): rnd("a", e)           # A still signs; its records no longer reach B
    if old == "restart":                                 # commits that were waiting for the replica are now local facts
        before = len(signed["a"][FAIL]); sh(f"docker restart {P}-pg-a"); wait(lambda: psql("a", "select 1") == "1", "pg a restart")
        for _ in range(5): rnd("a", FAIL)                # the client retries the same vote
        q = f"select count(*) from signed_attestations where target_epoch={FAIL}"
        print("votes for the failover epoch: old database", psql("a", q), "replica", psql("b", q), file=sys.stderr)
        print("old site signed before restart", before, "after restart and retry", len(signed["a"][FAIL]), file=sys.stderr)
    if old in ("dead", "crash"): sh(f"docker kill {P}-w3s-a {P}-pg-a")
    t0 = time.time(); psql("b", "select pg_promote()")
    stale = psql("b", "select count(*) from signed_attestations"); 
    if wm:                                               # nothing A could have signed is above FAIL
        out = sh(f"docker run --rm --network {P}-b {W3S} eth2 --network=mainnet --slashing-protection-db-url=jdbc:postgresql://{P}-pg-b:5432/w3s "
                 f"--slashing-protection-db-username=postgres --slashing-protection-db-password=x watermark-repair --epoch={FAIL+1} --slot={(FAIL+2)*32}")
        done = f"all {n} validators" in out or str(n) in out
        if not done: sys.exit("watermark repair did not cover every key:\n" + out)
        print(out.splitlines()[-1], file=sys.stderr)
    signer("b"); ready = time.time() - t0
    for e in range(FAIL, END + 1):
        rnd("b", e)
        if old == "alive": rnd("a", e + 1) if e < END else None
    dbl = {e: len(signed["a"][e] & signed["b"][e]) for e in range(START, END + 1)}
    res = {"scenario": name, "keys": n, "sync": sync, "old_site": old, "watermark": wm,
           "slashable_double_votes": sum(dbl.values()), "validators_slashable": len(set().union(*[signed["a"][e] & signed["b"][e] for e in dbl])),
           "votes_missing_from_replica": sum(len(v) for v in signed["a"].values()) - int(stale) if old in ("dead", "crash") else None,
           "first_epoch_b_signed_all": next((e for e in range(FAIL, END + 1) if len(signed["b"][e]) == n), None),
           "promote_to_signer_ready_s": round(ready, 1), "codes": {f"{h}:{e}": dict(c) for (h, e), c in sorted(codes.items())},
           "refusals": {f"{h}:{s}": b for (h, s), b in sample.items()}}
    print(json.dumps(res, indent=1)); json.dump(res, open(f"{HERE}/results/{name}.json", "w"), indent=1); clean()
if __name__ == "__main__":
    main(sys.argv[1], int(sys.argv[2]) if len(sys.argv) > 2 else 200)
