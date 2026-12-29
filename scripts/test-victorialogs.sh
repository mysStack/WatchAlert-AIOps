#!/usr/bin/env bash
# Run from the repository root on Linux with Docker's local bridge.
set -euo pipefail
name=$(docker run --rm --memory=512m --cpus=1 -d victoriametrics/victoria-logs:v1.35.0@sha256:70f4e739c3594a603487491355d9480f9483e9124c841bc61352951c323a7842 -storageDataPath=/tmp/test-vl)
trap 'docker stop -t 2 "$name" >/dev/null' EXIT
ip=$(docker inspect "$name" --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}')
test -n "$ip"
export W8T_TEST_VICTORIALOGS_URL=http://$ip:9428
export NO_PROXY="$ip" no_proxy="$ip"
curl -fsS --max-time 5 --retry-connrefused --retry 5 "$W8T_TEST_VICTORIALOGS_URL/health"
python3 -c 'import json;[print(json.dumps({"_msg":"aiops-fixture","test_id":str(i)})) for i in range(800)]' |curl -fsS --max-time 10 -H 'Content-Type: application/stream+json' --data-binary @- "$W8T_TEST_VICTORIALOGS_URL/insert/jsonline"
for attempt in {1..20}; do
    count=$(curl -fsSG --max-time 5 --data-urlencode 'query=* | stats count()' "$W8T_TEST_VICTORIALOGS_URL/select/logsql/query" |
        python3 -c 'import json,sys;print(json.load(sys.stdin)["count(*)"])')
    if [[ "$count" == 800 ]]; then break; fi
    sleep 1
done
[[ "$count" == 800 ]] || { echo "Expected 800 rows, got $count" >&2; exit 1; }
go test -mod=readonly -count=1 -run '^TestVictoriaLogsAlertCycle$' -v ./alert/eval
