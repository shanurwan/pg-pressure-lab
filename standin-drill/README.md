# Card payments after stand-in

A card issuer's system stops answering, so the card processor approves or declines purchases on its
behalf (*stand-in*). When the issuer is back, the processor sends it an *advice* for each decision.
**Does the issuer's ledger match what the shop was told?**

This drill plays the processor. It breaks the link to an issuer that keeps its ledger in PostgreSQL,
stands in, sends the advices, then checks every purchase and every balance.

## The surprise: the advice can arrive first

The usual rule is *skip the advice if the original request was already processed*. It says nothing about
the other order. If the original is still waiting in a queue, the issuer books the advice, then the
original arrives, looks new, and is booked too. The customer pays twice.

The fix is to record the advice's decision under the **original's** message id, in the same transaction
as the booking. The late original is then recognised and answered from that record.

**The transaction alone is not enough.** When both messages arrive at the same moment, each can check
for the other before either commits. With 300 cards, `READ COMMITTED`, three runs:

| | Cards charged twice |
|---|---:|
| transaction only | 158–218 of 300 |
| transaction, and `SELECT ... FOR UPDATE` on the account row first | **0** |

## Results

Purchases with wrong money, range over three seeds (467 to 559 purchases per run, 5-second fault):

| How the issuer handles repeats | Two cards share a transaction id | Issuer down | Advice sent twice | Original after its advice | Issuer's answer too late |
|---|---:|---:|---:|---:|---:|
| `none`: book everything | 0 | 0 | 96–110 | 161–167 | 172–181 |
| `tid-only`: one booking per transaction id | 18–31 | 0 | 0 | 0 | 61–82 |
| `skip-if-processed`: the usual rule | 0 | 0 | 0 | 164–174 | 61–82 |
| **`final-outcome`: the fix** | **0** | **0** | **0** | **0** | **0** |

**The last column depends on the processor.** The issuer approves and holds the money, but too late:
stand-in has already declined. Skipping the advice leaves the hold in place. `final-outcome` moves the
account to what the shop was told. A processor that sends a separate reversal here would fix part of
this itself, so ask yours.

A sixth check, `balance-listing`, catches an issuer that lists held funds with the wrong sign, which makes
stand-in think customers have more money than they do.

The code is [`store.go`](cmd/issuer/store.go) and [`policy.go`](cmd/issuer/policy.go), and the lock test is
`TestAdviceRacesOriginal` in [`store_test.go`](cmd/issuer/store_test.go). Raw reports are in [`results/`](results).

## Run it

From this folder:

```
docker compose up --build --abort-on-container-exit --exit-code-from drill
MODE=skip-if-processed docker compose up --build --abort-on-container-exit --exit-code-from drill
```

The first passes. The second exits 1 and names the scenarios that failed. Each takes about 80 seconds plus
the first build. CI runs every issuer and fails if one passes where it should fail, or fails for any
reason other than wrong money ([`scripts/matrix.sh`](scripts/matrix.sh)).

## Test another issuer

`drill -url http://your-test-issuer` works with any database behind it. It needs these endpoints, on a test
system only, because reset wipes data:

| Endpoint | Purpose |
|---|---|
| `POST /fast` | authorisations (`0100`) and advices (`0120`), fields in [`fast.go`](internal/fast/fast.go) |
| `POST /drill/reset` | replace all accounts with the given list |
| `GET /drill/state` | return accounts and postings |
| `GET /healthz` | answer 200 when ready |

A run also fails if it proved nothing, for example if stand-in never had to decline.

## Limits

- The processor is simulated. The message shape and the defaults (500 ms, three resends) follow one
  processor's public documentation. Reversals, partial approvals and clearing are left out.
- The faults are severe on purpose. The counts show which rules break, not how often it happens in production.
- `recovery_seconds` in the reports depends on the machine. Don't compare it between hosts.
