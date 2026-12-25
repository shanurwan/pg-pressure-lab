# signer-failover: Ethereum validators on a replicated slashing database

Two questions for anyone running Ethereum validators behind a remote signer:

1. The validator site is down. Can you start a backup without getting slashed?
2. The tunnel to the signer is down. Will your alerts say so?

Both come from [stakefish's](https://stake.fish) public post-mortems of [17 May](https://research.lido.fi/t/11690) and
[7-8 August 2026](https://research.lido.fi/t/11942). Their detail made these drills possible. This is an independent project. It tests
ideas from the reports, not what stakefish runs today; the August report says its high-availability work is already complete.

**[Replay every run in the browser](https://shanurwan.github.io/pg-pressure-lab/signer-failover/)**. The page is built from the recorded results by [`site.py`](site.py).

## 1. Failing over without slashing

Web3Signer 26.12.0 with its PostgreSQL slashing database, 200 throwaway keys. The drill forces the two sites to vote for different heads,
so any validator signed for by both in one epoch is slashable. That is the worst case, not a typical day.

| Slashing database | What happened | Slashable validators |
|---|---|---|
| Shared by both clients | Two validator clients race on one signer | **0** of 200 |
| Async replica, link healthy | Old site crashes, backup starts at once | **0** of 200 |
| Async replica, link cut 3 epochs earlier | Old site dies, backup starts in the same epoch | **200** of 200 |
| Async replica, link cut 3 epochs earlier | Old site still alive, backup starts | **200** of 200 |
| Async replica, link cut 3 epochs earlier | Old site off, low watermark raised, backup starts | **0** of 200 |
| Sync replica, link cut | Old site alive but untouched, backup starts | **0** of 200 |
| Sync replica, link cut during a vote | Old PostgreSQL restarted, vote retried, backup starts | **8** of 8; 0 of 200 |

With slashing protection turned off, the race in the first row double-signed all 1,200 duties.

The last row shows a gap in synchronous replication. A vote waiting for the replica is already committed on the old primary. After a restart, Web3Signer
finds it there, treats the retry as a repeat and signs it. The replica never saw it. With 8 keys, all 8 became slashable. With 200, ten votes were
stranded the same way, but the other waiting votes held the signer's database connections, so no retry got through. That is luck, not protection.

### What to do

1. **Signer and its database still up:** start the backup client against the same signer. It signs only one distinct vote per validator and target
   epoch. Every client must use that signer, with protection on.
2. **Signer lost:** first prove the old site is off **and will stay off when power or network returns**: disable boot, remove its keys, or cut its
   access to them. Then, whatever the replication mode:

   1. Promote the replica.
   2. Read the current epoch `E` from the clock, after the old site is confirmed off, and raise the low watermark:

      ```
      web3signer eth2 ... watermark-repair --epoch=$((E+1)) --slot=$(((E+2)*32))
      ```

   3. Check that the number of validators it reports equals your key count. A key added after replication stopped is not covered.
   4. Start the signer, then the client.

   The signer refused every vote up to `E+1` and signed for all keys from `E+2`. At mainnet speed that is 6 to 13 minutes (calculated), as long as the
   chain is justifying normally.
3. **Cannot prove the old site is off:** do not start the backup. A watermark on the backup does not stop the old site.

Never restart the old site on its old database. Rebuild it from the new primary.

A synchronous replica narrows the risk but does not replace step 2. It also stops the old site from signing whenever the link breaks.

## 2. Noticing a dead tunnel

Debian 12, `ifupdown`, `wg-quick@wg0`, node_exporter 1.13.1, Prometheus. Recorded in [`tunnel/results`](tunnel/results).

| State | `node_network_up{device="wg0"} == 0` | Ping | Request to the signer |
|---|---|---|---|
| Healthy | **fires** | ok | ok |
| `wg0` gone, unit still `active` | **silent** | fails | fails |
| Signer process hung | fires | **ok** | fails |

- WireGuard interfaces report their state as `unknown`, so `node_network_up` is 0 on a healthy tunnel. When the interface disappears, so does the
  metric. The report names the metric, not the rule; `== 0` is the obvious way to use it.
- Alert on a real request to the signer, and on the interface going missing. `absent()` works for one host. For a fleet:
  `up{job="node"} == 1 unless on(instance) node_network_info{device="wg0"}` (not tested here).
- `BindsTo=networking.service` survives a restart, but after a separate stop and start the tunnel stays down. Adding `Wants=wg-quick@wg0.service` to
  `networking.service` fixes that. A ping watchdog like the one in the report also recovered it.
- A ping watchdog does not see a hung signer.

## Limits

- No Ethereum network: the drill sends requests straight to Web3Signer, with epochs compressed.
- Attestations only. The `--slot` value comes from Web3Signer's source, which refuses slots below it; block proposals were not tested.
- A request that times out counts as not signed. A few did in some runs.
- Everything runs on one host. Timings are not production figures.
- Restarting networking did not remove `wg0` in this lab, so the drill deletes it to reach the state the report describes.

## Run it

```
cd signer-failover/failover && python3 drill.py async-old-site-dead && python3 shared.py     # Docker, Python 3.9+
```

`tunnel/` runs as root in a throwaway Debian 12 VM, with the node_exporter tarball saved as `ne.tgz`:
`setup.sh`, then `probe.sh`, `fixes.sh` or `alerts.sh`.
