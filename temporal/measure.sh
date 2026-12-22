#!/bin/bash
# Transaction IDs, commits and WAL per workflow, by workflow shape. Each shape: idle rate, 30 s load, drain, count. arg = repetition
N=tpgx$1; BW=ghcr.io/temporalio/benchmark-workers:main
clean(){ docker rm -f $N-pg $N-t $N-w $N-r >/dev/null 2>&1; docker network rm $N >/dev/null 2>&1; }
trap clean EXIT; clean; docker network create $N >/dev/null
docker run -d --name $N-pg --network $N --memory 1g -e POSTGRES_USER=temporal -e POSTGRES_PASSWORD=temporal postgres:17 >/dev/null; sleep 6
docker run -d --name $N-t --network $N --memory 1200m -e DB=postgres12 -e DB_PORT=5432 -e POSTGRES_USER=temporal -e POSTGRES_PWD=temporal -e POSTGRES_SEEDS=$N-pg -e NUM_HISTORY_SHARDS=16 temporalio/auto-setup:1.29.1 >/dev/null
for i in $(seq 60); do docker exec $N-t sh -c 'temporal operator cluster health --address $(hostname -i):7233' 2>/dev/null | grep -q SERVING && break; sleep 2; done; sleep 12
E="-e TEMPORAL_GRPC_ENDPOINT=$N-t:7233 -e TEMPORAL_NAMESPACE=default"
docker run -d --name $N-w --network $N --memory 500m $E -e TEMPORAL_WORKFLOW_TASK_POLLERS=16 -e TEMPORAL_ACTIVITY_TASK_POLLERS=16 $BW >/dev/null; sleep 5
q(){ docker exec $N-pg psql -U temporal -d temporal -Atc "$1"; }
s(){ q "select pg_snapshot_xmax(pg_current_snapshot())||' '||(select xact_commit from pg_stat_database where datname='temporal')||' '||pg_wal_lsn_diff(pg_current_wal_lsn(),'0/0')::bigint||' '||(select count(*) from current_executions where state=3)||' '||(select count(*) from current_executions where state<>3)"; }
a=($(s)); sleep 20; b=($(s)); idle=$(( (b[0]-a[0]) )); echo "idle: $idle xids in 20 s"
run(){ name=$1; shift; a=($(s)); t0=$(date +%s)
 docker run -d --name $N-r --network $N --memory 300m $E $BW runner -c 8 "$@" >/dev/null; sleep 30; docker logs --tail 1 $N-r 2>&1 | cut -c1-200; docker rm -f $N-r >/dev/null
 for i in $(seq 15); do sleep 2; b=($(s)); [ "${b[4]}" = 0 ] && break; done; sleep 3; b=($(s)); t1=$(date +%s)
 python3 -c "
wf=${b[3]}-${a[3]}; x=${b[0]}-${a[0]}-($idle/20)*($t1-$t0)
print('RESULT $name wf=%d open=%d xids/wf=%.1f commits/wf=%.1f walKB/wf=%.1f'%(wf,${b[4]},x/wf if wf else 0,(${b[1]}-${a[1]})/max(wf,1),(${b[2]}-${a[2]})/1024/max(wf,1)))"; }
run act1  -t ExecuteActivity '{"Count":1,"Activity":"Echo","Input":{"Message":"test"}}'
run act3  -t ExecuteActivity '{"Count":3,"Activity":"Echo","Input":{"Message":"test"}}'
run act10 -t ExecuteActivity '{"Count":10,"Activity":"Echo","Input":{"Message":"test"}}'
run dsl_sleep -t DSLWorkflow '[{"a":"Echo","i":{"Message":"a"}},{"a":"Sleep","i":{"SleepTimeInSeconds":1}},{"a":"Echo","i":{"Message":"b"}}]'
