-- What a self-hosted Temporal database would run out of first, and what is blocking its cleanup.
-- Read-only. PostgreSQL 14 or later. Run it on the primary, against the Temporal persistence database, as a role in pg_monitor:
--   psql "$DATABASE_URL" -X -f runway.sql
-- Options: -v secs=600 (sample longer, default 60)   -v free_gb=200 (free space on the volume that holds pg_wal)
\set ON_ERROR_STOP on
\set QUIET on
\pset footer off
\pset null '-'
\if :{?secs}
\else
  \set secs 60
\endif
\if :{?free_gb}
\else
  \set free_gb NULL
\endif
\setenv RUNWAY_SECS :secs

-- Settings are local to each transaction, so nothing leaks into a shared PgBouncer connection.
begin transaction read only;
set local statement_timeout = '30s';
select pg_has_role(current_user, 'pg_read_all_stats', 'usage') as can_see \gset
select pg_snapshot_xmax(pg_current_snapshot())::text::numeric as x0, pg_current_wal_lsn() as w0,
       extract(epoch from clock_timestamp()) as t0 \gset
commit;
\if :can_see
\else
  \echo WARNING: this role is not in pg_monitor, so open transactions of other users are hidden.
\endif
\echo Sampling for :secs seconds ...
\! sleep $RUNWAY_SECS

begin transaction read only;
set local statement_timeout = '30s';
-- PostgreSQL stops assigning transaction IDs 3,000,000 before the 2^31 limit.
select 2147483647 - 3000000 as xid_stop \gset
select (pg_snapshot_xmax(pg_current_snapshot())::text::numeric - :x0) / s as xid_rate,
       pg_wal_lsn_diff(pg_current_wal_lsn(), :'w0') / s as wal_rate
from (select extract(epoch from clock_timestamp()) - :t0 as s) t \gset

\echo
\echo == 1. Disk: WAL written, and WAL kept for replication slots ==
select pg_size_pretty((:wal_rate * 86400)::numeric) as wal_written_per_day,
       case when :wal_rate > 0 then round((:free_gb)::numeric * 1073741824 / (:wal_rate * 86400), 1) end as days_to_fill_free_gb_if_a_slot_stops,
       current_setting('max_slot_wal_keep_size') as max_slot_wal_keep_size;
select slot_name, slot_type, case when active then 'active' else 'INACTIVE' end as state, wal_status,
       pg_size_pretty(pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)) as wal_kept
from pg_replication_slots order by pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn) desc nulls last;

\echo == 2. Transaction IDs: days left if cleanup were blocked from now on ==
select datname as database, age(datfrozenxid) as oldest_xid_age,
       to_char(greatest(:xid_stop - age(datfrozenxid), 0), 'FM9,999,999,999') as ids_left,
       round(:xid_rate, 1) as ids_per_second,
       case when :xid_rate > 0 then to_char(greatest(:xid_stop - age(datfrozenxid), 0) / :xid_rate / 86400, 'FM999,999,990.0') end as days_left,
       mxid_age(datminmxid) as oldest_multixact_age
from pg_database order by age(datfrozenxid) desc;

\echo == 3. What is blocking cleanup, oldest first ==
\echo Transactions open for less than 5 minutes are left out. No rows means none of these blockers was found;
\echo vacuum can still be disabled, too slow or failing. Temporary tables are checked in this database only.
with h as (
  select 'open transaction' as kind,
         format('pid %s, user %s, app "%s", %s, open for %s', a.pid, a.usename, a.application_name, a.state,
                date_trunc('second', clock_timestamp() - a.xact_start)) as holder,
         greatest(age(a.backend_xmin), age(a.backend_xid)) as xids_held,
         format('find out what it is, then: select pg_terminate_backend(%s);', a.pid) as release_with
  from pg_stat_activity a
  where (a.backend_xmin is not null or a.backend_xid is not null)
    and a.pid <> pg_backend_pid() and a.backend_type not in ('walsender', 'autovacuum worker')
    and a.xact_start < clock_timestamp() - interval '5 minutes'
    and not exists (select 1 from pg_stat_progress_vacuum v where v.pid = a.pid)
  union all
  select 'replication slot', format('%s (%s, %s)', slot_name, slot_type, case when active then 'active' else 'INACTIVE' end),
         greatest(age(xmin), age(catalog_xmin)),
         format('only if its consumer or standby is gone for good: select pg_drop_replication_slot(%L);', slot_name)
  from pg_replication_slots
  where (xmin is not null or catalog_xmin is not null) and wal_status is distinct from 'lost'
  union all
  select 'prepared transaction', format('%s, owner %s, prepared %s', gid, owner, prepared::timestamp(0)), age(transaction),
         format('find out who prepared it, then in database %s: rollback prepared %L; or commit prepared %L;', database, gid, gid)
  from pg_prepared_xacts
  union all
  select 'standby feedback', format('%s from %s', application_name, client_addr), age(backend_xmin),
         'find the long query on that standby'
  from pg_stat_replication where backend_xmin is not null
  union all
  select 'temporary table', c.oid::regclass::text, age(c.relfrozenxid), 'autovacuum cannot clean it: close the session that owns it'
  from pg_class c where c.relpersistence = 't' and c.relfrozenxid <> '0' and age(c.relfrozenxid) > 10000000
)
select kind, holder, xids_held, release_with from h order by xids_held desc nulls last limit 10;

\echo == 4. Tables with the oldest transaction IDs, system catalogs included ==
select c.oid::regclass as "table", age(c.relfrozenxid) as xid_age, s.n_dead_tup as dead_rows,
       pg_size_pretty(pg_table_size(c.oid)) as size,
       date_trunc('second', greatest(s.last_autovacuum, s.last_vacuum)) as last_vacuum
from pg_class c left join pg_stat_all_tables s on s.relid = c.oid
where c.relkind in ('r', 'm', 't') and c.relfrozenxid <> '0'
order by age(c.relfrozenxid) desc, s.n_dead_tup desc nulls last limit 8;
commit;
