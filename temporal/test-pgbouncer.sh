#!/bin/bash
# The check must leave nothing behind on a shared PgBouncer connection (transaction mode, one server connection).
H=$(cd "$(dirname "$0")" && pwd); N=tpgbnc
trap 'docker rm -fv $N-pg $N-b >/dev/null 2>&1; docker network rm $N >/dev/null 2>&1' EXIT
docker network create $N >/dev/null
docker run -d --name $N-pg --network $N --memory 400m -e POSTGRES_PASSWORD=x -e POSTGRES_HOST_AUTH_METHOD=trust postgres:17 >/dev/null
docker run -d --name $N-b --network $N --memory 100m -e DB_HOST=$N-pg -e DB_USER=postgres -e DB_PASSWORD=x -e DB_NAME=postgres -e POOL_MODE=transaction -e DEFAULT_POOL_SIZE=1 -e AUTH_TYPE=trust edoburu/pgbouncer:latest >/dev/null; sleep 8
b(){ docker exec -i $N-pg psql -h $N-b -U postgres -d postgres -X "$@" 2>&1; }
b -v secs=2 < $H/runway.sql | tail -4
echo "after: timeout=$(b -Atc 'show statement_timeout') read_only=$(b -Atc 'show default_transaction_read_only') write: $(b -Atc 'create table leak(i int)')"
