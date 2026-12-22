#!/bin/bash
# Drill: a forgotten logical replication slot blocks cleanup until PostgreSQL refuses writes under Temporal; then recover.
# The 2.1 billion IDs are skipped with pg_resetwal on a throwaway database. Never do that to a database you care about.
N=${N:-tpgstop}; BW=ghcr.io/temporalio/benchmark-workers:main; H=$(cd "$(dirname "$0")" && pwd)
clean(){ docker rm -f $N-pg $N-t $N-w $N-r >/dev/null 2>&1; docker network rm $N >/dev/null 2>&1; docker volume rm $N >/dev/null 2>&1; }
trap clean EXIT; clean; docker network create $N >/dev/null; docker volume create $N >/dev/null
say(){ echo "[$(date +%T)] $*"; }
q(){ docker exec $N-pg psql -U temporal -d temporal -Atc "$1" 2>&1; }
docker run -d --name $N-pg --network $N --memory 1g -v $N:/var/lib/postgresql/data -e POSTGRES_USER=temporal -e POSTGRES_PASSWORD=temporal postgres:17 -c wal_level=logical >/dev/null; sleep 6
docker run -d --name $N-t --network $N --memory 1200m -e DB=postgres12 -e DB_PORT=5432 -e POSTGRES_USER=temporal -e POSTGRES_PWD=temporal -e POSTGRES_SEEDS=$N-pg -e NUM_HISTORY_SHARDS=16 temporalio/auto-setup:1.29.1 >/dev/null
up(){ for i in $(seq 40); do docker exec $N-t sh -c 'temporal operator cluster health --address $(hostname -i):7233' 2>/dev/null | grep -q SERVING && return; sleep 2; done; say "temporal did not come up"; }
up; sleep 10
q "select 'slot: '||slot_name from pg_create_logical_replication_slot('old_cdc','pgoutput')"
docker stop $N-t >/dev/null; docker stop $N-pg >/dev/null
# 25,000 IDs before the refusal point (oldest datfrozenxid is about 730)
X=$((730 + 2147483648 - 3000000 - 25000)); SEG=$(printf %04X $((X/1048576)))
docker run --rm -u postgres -v $N:/d postgres:17 bash -c "pg_resetwal -x $X /d && head -c 262144 /dev/zero > /d/pg_xact/$SEG" | tail -1
docker start $N-pg >/dev/null; sleep 5; docker logs --tail 4 $N-pg 2>&1 | cut -c1-220
q "select 'oldest age '||max(age(datfrozenxid)) from pg_database"
docker start $N-t >/dev/null; up
E="-e TEMPORAL_GRPC_ENDPOINT=$N-t:7233 -e TEMPORAL_NAMESPACE=default"
docker run -d --name $N-w --network $N --memory 500m $E $BW >/dev/null
docker run -d --name $N-r --network $N --memory 300m $E $BW runner -c 10 -t ExecuteActivity '{"Count":3,"Activity":"Echo","Input":{"Message":"test"}}' >/dev/null; sleep 12
say "RUNWAY before"; docker exec -i $N-pg psql -U temporal -d temporal -X -v secs=10 < $H/runway.sql
ok=no; for i in $(seq 150); do e=$(q "create temp table t(i int)"); echo "$e" | grep -q "ERROR.*not accepting" && { ok=yes; break; }; sleep 1; done
[ $ok = yes ] || { say "INVALID RUN: never refused"; exit 1; }
say "REFUSED: $e"; c1=$(q "select count(*) from current_executions where state=3"); sleep 10; c2=$(q "select count(*) from current_executions where state=3"); say "workflows finished: $c1, 10 s later: $c2"
docker logs $N-t 2>&1 | grep -oE 'database is not accepting commands[^"\\]*' | sort | uniq -c | sort -rn | head -3
docker exec $N-t sh -c 'timeout 8 temporal workflow start --address $(hostname -i):7233 --task-queue x --type T' 2>&1 | tail -2 | cut -c1-300
vac(){ docker exec $N-pg vacuumdb -U temporal -a -q "$@" 2>&1 | grep -E "error|ERROR|CONTEXT" | head -3 | cut -c1-260; q "select 'oldest age now '||max(age(datfrozenxid)) from pg_database where datallowconn"; }
say "1. VACUUM (TRUNCATE off) with the slot still there"; vac --no-truncate
say "2. drop the slot, plain VACUUM"; q "select pg_drop_replication_slot('old_cdc')"; vac
t0=$(date +%s%N); say "3. VACUUM (TRUNCATE off)"; vac --no-truncate; say "took $(( ($(date +%s%N)-t0)/1000000 )) ms"
for i in $(seq 30); do e=$(q "create temp table t(i int)"); echo "$e" | grep -q "ERROR" || break; sleep 1; done; say "after: $e (try $i)"
sleep 10; c3=$(q "select count(*) from current_executions where state=3"); say "workflows finished now: $c3"
