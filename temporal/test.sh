#!/bin/bash
# Runs runway.sql on each PostgreSQL version against real blockers.
H=$(cd "$(dirname "$0")" && pwd)
one(){ v=$1; N=tpgtest-$v; f=0; docker rm -fv $N >/dev/null 2>&1
 ok(){ if grep -qE "$2" <<<"$out"; then echo "pg$v ok   $1"; else echo "pg$v FAIL $1"; f=1; fi; }
 no(){ if grep -qE "$2" <<<"$out"; then echo "pg$v FAIL $1"; f=1; else echo "pg$v ok   $1"; fi; }
 docker run -d --name $N --memory 400m -e POSTGRES_PASSWORD=x postgres:$v -c wal_level=logical -c max_prepared_transactions=5 >/dev/null
 for i in $(seq 30); do docker exec $N psql -U postgres -h localhost -Atc 'select 1' >/dev/null 2>&1 && break; sleep 1; done
 q(){ docker exec $N psql -U postgres -Atc "$1" 2>&1; }; r(){ sed "s/interval '5 minutes'/interval '1 second'/" $H/runway.sql | docker exec -i $N psql -U ${1:-postgres} -d postgres -X -v secs=2 -v free_gb=10 2>&1; }
 q "create role mon login; grant pg_monitor to mon; create role plain login" >/dev/null
 out=$(r mon); ok "runs with pg_monitor only" "== 4"; no "no errors" "ERROR|unterminated|invalid"; no "clean db lists no blocker" "terminate_backend|pg_drop_repl|rollback prepared"; no "no role warning" "WARNING"
 out=$(r plain); ok "warns without pg_monitor" "WARNING: this role"
 q "create table t(i int)" >/dev/null; q "select pg_create_logical_replication_slot('old_cdc','pgoutput')" >/dev/null; docker exec $N psql -U postgres -c "begin; insert into t values (1); prepare transaction 'lost2pc'" >/dev/null
 docker exec -d $N psql -U postgres -c "begin; insert into t values (2); select pg_sleep(60)"; sleep 3
 x1=$(q "select pg_snapshot_xmax(pg_current_snapshot())"); out=$(r mon); x2=$(q "select pg_snapshot_xmax(pg_current_snapshot())")
 ok "finds slot" "old_cdc \(logical, INACTIVE\)"; ok "finds prepared transaction" "rollback prepared 'lost2pc'"; ok "finds open transaction" "pg_terminate_backend\([0-9]+\)"
 [ "$x1" = "$x2" ] && echo "pg$v ok   uses no transaction IDs" || { echo "pg$v FAIL used IDs $x1 $x2"; f=1; }
 q "alter system set max_slot_wal_keep_size='1MB'" >/dev/null; q "select pg_reload_conf()" >/dev/null
 for i in 1 2 3 4 5; do q "insert into t select generate_series(1,1000)" >/dev/null; q "select pg_switch_wal()" >/dev/null; done; q checkpoint >/dev/null
 out=$(r mon); ok "slot shown as lost" "old_cdc.*lost"; no "lost slot not listed as blocker" "pg_drop_replication_slot"
 docker rm -fv $N >/dev/null 2>&1; return $f; }
for v in ${@:-15 16 17 18}; do one $v & done; wait
