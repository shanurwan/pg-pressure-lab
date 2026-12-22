# Temporal on PostgreSQL: what runs out first

What a self-hosted Temporal database would run out of first if cleanup got stuck, how fast, and what is blocking it.

```sh
psql "$DATABASE_URL" -X -f runway.sql                    # about a minute
psql "$DATABASE_URL" -X -v free_gb=200 -f runway.sql     # also: days until 200 GB of free disk is gone
```

One read-only file, [`runway.sql`](runway.sql). Run it on the primary, against the Temporal persistence database, as a role in `pg_monitor`. Safe through PgBouncer.

## Why

Temporal writes to PostgreSQL several times for every step of a workflow. Measured on Temporal 1.29.1 and PostgreSQL 17, two runs each:

| Workflow | Transaction IDs | WAL |
|---|---|---|
| 1 activity | 16.2, 16.2 | 83 KB |
| 3 activities | 30.3, 30.2 | 103, 104 KB |
| 10 activities | 80.5, 80.7 | 178, 177 KB |

A healthy cluster recycles both. When something blocks that, two clocks start. For three-activity workflows, calculated from the numbers above:

| Workflows a day | WAL kept by a forgotten replication slot | Transaction IDs run out |
|---|---|---|
| 1 million | about 100 GB a day | in 71 days |
| 5 million | about 500 GB a day | in 14 days |
| 10 million | about 1 TB a day | in 7 days |

- **A forgotten replication slot fills the disk first**, unless `max_slot_wal_keep_size` is set. It is off by default.
- **A forgotten prepared transaction, a session left open, or vacuum that is off or failing** keeps no WAL, so transaction IDs (and table bloat) are the limit. When the IDs run out, PostgreSQL refuses new write transactions until someone fixes it.

## What running out of IDs looks like

`drill-stop.sh` blocks cleanup, moves a throwaway database close to the limit and lets Temporal run into it.

- PostgreSQL answers `database is not accepting commands that assign new transaction IDs` (PostgreSQL 17 wording). Temporal completes no workflows.
- **Temporal's own tables look healthy**: vacuumed seconds ago, few dead rows. A logical slot holds back only the system catalogs, so watching Temporal's tables doesn't show it. Section 4 of the script includes the catalogs.
- Vacuuming changes nothing while the blocker exists.
- **With the blocker gone, a plain `VACUUM` can still fail**, with that same error `while truncating relation`: shrinking a table file needs a transaction ID, and there are none left. It failed this way in 3 of 3 runs, on `tasks` or `activity_info_maps`.
- **`VACUUM (TRUNCATE off)` works** (`vacuumdb --all --no-truncate`). It took 0.3 s on this small database; a large one takes much longer. New writes were accepted 6 to 11 s later, and Temporal carried on without a restart.

## Limits

- Small databases on one Docker host. Use the rates the script measures on your cluster, not the tables above. WAL per workflow was 103 to 129 KB across runs; it depends on payload size and checkpoint settings.
- The days for transaction IDs start from a freshly vacuumed database. The script uses your real starting point.
- A one-minute sample misses daily peaks. Use `-v secs=600` at a busy time.
- The drill uses a replication slot as the blocker and skips two billion IDs with `pg_resetwal`, so it does not show the disk filling first. Never run `pg_resetwal` on a database you care about.
- Multixact age is shown, but no days are calculated for it.
- The script prints the command that would release each blocker. Find out what the blocker is before you run it.

## Tests

`test.sh` checks the script against real blockers on PostgreSQL 15, 16, 17 and 18. `test-pgbouncer.sh` checks that it leaves no settings behind on a shared connection. `measure.sh` produced the per-workflow numbers.

Part of [pg-pressure-lab](../README.md). Related drill there: [a forgotten transaction holds back VACUUM](../README.md#a-forgotten-transaction-holds-back-vacuum).
