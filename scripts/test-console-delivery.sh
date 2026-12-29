#!/usr/bin/env bash
# Run locally on Linux. Only disposable sockets under a private temporary directory.
# No network, no host database credentials, no persisted database data.
cd "$(dirname "$0")/.." || exit 1
umask 077
set -euo pipefail
testdir=$(mktemp -d)
mkdir "$testdir/sock"
chmod 777 "$testdir/sock"
db=""
rc=""
cleanup(){
 if [[ -n "$db" ]]; then docker stop -t 5 "$db" >/dev/null || true; fi
 if [[ -n "$rc" ]]; then docker stop -t 3 "$rc" >/dev/null || true; fi
 rm -f "$testdir"/sock/{mysql.sock,mysql.sock.lock,cache.sock,mysql.pid}
 rmdir "$testdir/sock" "$testdir"
}
trap cleanup EXIT
db=$(docker run --rm --network none -d -v "$testdir/sock:/sockets" --tmpfs /testdata:rw,size=512m --entrypoint sh "${MYSQL_TEST_IMAGE:-ubuntu/mysql:8.4-26.04_stable}" -ec '
chown mysql:mysql /testdata
mysqld --no-defaults --user=mysql --datadir=/testdata --initialize-insecure >/dev/null 2>&1
exec mysqld --no-defaults --user=mysql --secure-file-priv=NULL --skip-networking --mysqlx=OFF --socket=/sockets/mysql.sock --pid-file=/sockets/mysql.pid --datadir=/testdata')
rc=$(docker run --rm --network none -d -v "$testdir/sock:/sockets" "${REDIS_TEST_IMAGE:-redis:7.2}" redis-server --save '' --appendonly no --port 0 --unixsocket /sockets/cache.sock --unixsocketperm 777)
for i in {1..45};do
 if [[ -S "$testdir/sock/mysql.sock" && -S "$testdir/sock/cache.sock" ]] && docker exec "$db" mysql --no-defaults -uroot --socket=/sockets/mysql.sock -e 'CREATE DATABASE wa_isolated_test; CREATE DATABASE wa_result_test;' 2>/dev/null; then break; fi
 sleep 1
done
[[ -S "$testdir/sock/mysql.sock" && -S "$testdir/sock/cache.sock" ]] || exit 1
export WA_ISOLATED_TEST_DIR="$testdir/sock"
go test -count=1 -mod=readonly ./alert/console ./internal/cache ./alert/consumer
