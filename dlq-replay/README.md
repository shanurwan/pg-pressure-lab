# Replaying a payment dead-letter queue

Salary advances wait in a dead-letter queue after a payout provider outage. The provider is back, and someone replays the queue. **Is every worker paid exactly once?**

This drill runs that on real Kafka and Postgres with six versions of the payout worker, then compares what the provider paid with what the app's database says.

## Results

300 advances per run, three seeds. Each fault hits about one advance in five; the worker is killed 20 times per run. The number is how many advances ended up wrong, and a range means the seeds differed.

| Scenario | `mark-first` | `new-key` | `stable-key` | `status-check` | `lookup` | `lookup-sweep` |
|---|---:|---:|---:|---:|---:|---:|
| no fault | 0 | 0 | 0 | 0 | 0 | 0 |
| reply lost once | 55–60 paid, not recorded | 55–60 paid twice | 0 | 0 | 0 | 0 |
| worker killed | 21–24 never paid, paid, not recorded | 21–24 paid twice | 0 | 0 | 0 | 0 |
| outage, DLQ replayed | 55–60 never paid | 0 | 0 | 0 | 0 | 0 |
| error saved under the key, DLQ replayed | 55–60 never paid | 0 | 55–60 never paid | 55–60 never paid | 0 | 0 |
| replies lost, DLQ replayed after keys expire | 55–60 paid, not recorded | 55–60 paid twice | 55–60 paid twice | 55–60 paid twice | 0 | 0 |
| outage, cancelled before replay | 0 | 55–60 paid after cancel | 55–60 paid after cancel | 0 | 0 | 0 |
| outage, DLQ expired before replay | 55–60 never paid | 55–60 never paid | 55–60 never paid | 55–60 never paid | 55–60 never paid | 0 |

The payout provider is simulated ([`provider.go`](provider.go)) and its payout count is the ground truth. Every run is in [`results/raw.json`](results/raw.json).

## What it shows

1. **An idempotency key protects a retry, not a replay.** The same key can fail in both directions:
   - *Paid twice.* The provider paid, the reply was lost, and by the time of the replay it had forgotten the key. Stripe removes API v1 keys once they are [at least 24 hours old and treats a reused key as a new request](https://docs.stripe.com/api/idempotent_requests). Adyen keeps them for [7 to 14 days](https://docs.adyen.com/development-resources/api-idempotency/).
   - *Never paid.* The provider saved its own error under the key and keeps returning it. Stripe v1 [does this, including for 500 errors](https://docs.stripe.com/api/idempotent_requests).
2. **Ask the provider before paying again.** `lookup` finds the payout by the advance ID. If it was paid, record it. If the provider answered with an error and has no payout, use a new key. If there was no reply at all, keep the old key, because that request may still be on its way.
3. **Marking an event as processed before paying loses it.** With `mark-first`, the first automatic retry sees the mark and reports success. The advance never reaches the DLQ, so there is nothing to replay and nothing to alert on.
4. **The DLQ is not the record of what is owed.** Kafka deletes messages after 7 days by default (`log.retention.hours=168`). On a standard SQS queue, moving a message to the DLQ [does not reset its age](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/sqs-dead-letter-queues.html), so it can expire sooner than the DLQ's own setting suggests. Only `lookup-sweep`, which also re-sends unfinished advances from the database, pays everyone.

## The six workers

| Worker | What it does |
|---|---|
| `mark-first` | Records the event ID, then pays. Seen before means skip. |
| `new-key` | Pays with a new provider key on every attempt. |
| `stable-key` | Uses the advance ID as the key on every attempt. |
| `status-check` | Same, and stops if the advance was cancelled. |
| `lookup` | Same, and asks the provider before any second attempt, as described above. |
| `lookup-sweep` | Same, and after the replay it re-sends advances the database still shows as unfinished. |

All of them skip an advance already marked as paid, hold a Postgres lock per advance during the payout call, and commit offsets only after a batch is handled. A failed advance is retried twice through a retry topic and then goes to the DLQ.

**Why not Kafka transactions or an outbox?** Kafka transactions cover Kafka reads and writes, not an HTTP call to a provider. An outbox makes sure the request is sent, not that it is paid once. The strongest help is a provider that rejects a repeated reference for good. If yours does, use it.

## Before you replay a payment DLQ

1. **When was the first payment attempt?** If it is older than the provider's key lifetime, the key no longer protects you. The age of the DLQ message is the wrong clock: SQS counts `ApproximateAgeOfOldestMessage` on a DLQ [from when the message moved there](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/sqs-dead-letter-queues.html). Store the time of the first attempt.
2. **Can the worker look up a payout by your own reference?** If not, match the parked advances against the provider's settlement report first.
3. **What changed while they waited?** Cancelled, paid by hand, or already past payday.
4. **Is anything missing from the queue?** Count unfinished advances in the database, not only messages in the DLQ.
5. **Replay a few, compare them with the provider, then replay the rest.**

Two alerts to have before that day: time since the first attempt, set below the provider's key lifetime, and advances still unfinished after an hour, counted from the database. Neither catches a double payment. Only comparing your records with the provider's does.

## Run it

```
docker compose run --rm drill
```

The 144 runs took 2 min 38 s, six at a time, on a 12-core machine. It exits with an error if `lookup-sweep` or a run without a fault gets anything wrong, and also if a fault did not happen: every scenario has a design it must break. For one seed:

```
docker compose run --rm drill go run . -brokers kafka:9092 -dsn postgres://postgres:drill@postgres:5432/postgres -seeds 1
```

## Limits

- One Kafka broker, one Postgres and one worker process, with no consumer group rebalance. This tests the worker's logic, not a Kafka failure.
- The sweep runs when the queues are idle. In production, sweep only advances older than your longest retry.
- Key expiry and DLQ expiry are triggered by the drill, not by waiting for days.
- `lookup` needs a provider that shows a payout as soon as it is accepted. If the lookup lags behind the payout and the key has expired or changed, a double payment is possible again.
- Cancelling is only tested after an outage in which nothing was paid.
