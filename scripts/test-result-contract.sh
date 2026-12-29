#!/usr/bin/env bash
# Pass the local Holmes Console checkout as the sole argument. No cluster or Slack credentials.
set -euo pipefail
umask 077
console=$(realpath "${1:?Holmes Console checkout required}")
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
network=wa-result-$(openssl rand -hex 6)
server=""
mock=""
cleanup(){
 if [[ -n "$server" ]];then docker rm -f "$server" >/dev/null || true;fi
 if [[ -n "$mock" ]];then docker rm -f "$mock" >/dev/null || true;fi
 docker network rm "$network" >/dev/null || true
 rm -f "$tmp"/{*.key,*.crt,token,hook,contract,watchalert-results.mjs,investigations.mjs,client.mjs,slack.mjs}
 rmdir "$tmp"
}
docker network create --internal "$network" >/dev/null
trap cleanup EXIT
cp "$console"/lib/{investigations,watchalert-results}.mjs "$tmp/"
CGO_ENABLED=0 go test -mod=readonly -tags resultcontract -c -o "$tmp/contract" ./alert/consumer
for name in watchalert-results.watchalert.svc client hooks.slack.com;do
 openssl req -newkey rsa:2048 -nodes -x509 -days 1 -subj "/CN=$name" -addext "subjectAltName=DNS:$name" -keyout "$tmp/$name.key" -out "$tmp/$name.crt" 2>/dev/null
done
openssl rand -hex 32 > "$tmp/token"
printf '%s' 'https://hooks.slack.com/services/TTEST/BTEST/TESTONLY' > "$tmp/hook"
cat > "$tmp/slack.mjs" <<'JS'
import https from 'node:https';
import {readFileSync,writeFileSync} from 'node:fs';
const cert=readFileSync('hooks.slack.com.crt'),key=readFileSync('hooks.slack.com.key');
let calls=0;
https.createServer({cert,key},async(req,res)=>{
 let raw='';for await(const chunk of req)raw+=chunk;
 const msg=JSON.parse(raw);
 if(req.method!=='POST'||req.url!=='/services/TTEST/BTEST/TESTONLY'||!msg.text.includes('等待人工审批')||!msg.text.includes('case01')||msg.mrkdwn!==false||raw.includes('TESTONLY'))throw Error('wrong message');
 writeFileSync('/tmp/calls',String(++calls));
 res.end('ok')
}).listen(443,'0.0.0.0')
JS
cat > "$tmp/client.mjs" <<'JS'
import {resultSender} from './watchalert-results.mjs';
import {readFileSync} from 'node:fs';
import assert from 'node:assert/strict';
const read=f=>readFileSync(f);
const input=JSON.parse(read('/tmp/input.json'));
const cfg={ca:read('watchalert-results.watchalert.svc.crt'),cert:read('client.crt'),key:read('client.key'),token:read('token').toString().trim()};
const send=resultSender(cfg);
await assert.rejects(resultSender({...cfg,ca:cfg.cert})(input));
await assert.rejects(resultSender({...cfg,cert:read('hooks.slack.com.crt'),key:read('hooks.slack.com.key')})(input));
assert.equal(await resultSender({...cfg,token:'Z'.repeat(40)})(input),401);
assert.equal(await send({...input,hook:'untrusted'}),400);
assert.equal(await send({...input,outcome:'execute'}),422);
assert.equal(await send({...input,tenantId:'other'}),403);
assert.equal(await send({...input,fingerprint:'wrong'}),409);
assert.equal(await send(input),200);
assert.equal(await send(input),200);
assert.equal(await send({...input,summary:'changed'}),409);
JS
opts=(--network "$network" --read-only --tmpfs /tmp -v "$tmp:/app:ro" -w /app)
mock=$(docker run -d "${opts[@]}" --network-alias hooks.slack.com node:22-alpine node slack.mjs)
server=$(docker run -d "${opts[@]}" --network-alias watchalert-results.watchalert.svc \
 -e WA_RESULT_CONTRACT=isolated -e WA_RESULTS_ENABLED=true -e WA_RESULTS_DEFER_P2=true \
 -e WA_RESULTS_CERT_FILE=/app/watchalert-results.watchalert.svc.crt -e WA_RESULTS_KEY_FILE=/app/watchalert-results.watchalert.svc.key \
 -e WA_RESULTS_CLIENT_CA_FILE=/app/client.crt -e WA_RESULTS_TOKEN_FILE=/app/token -e WA_RESULTS_NOTICE=n \
 -e WA_SLACK_WEBHOOK_FILE=/app/hook -e WA_SLACK_TENANT=test -e SSL_CERT_FILE=/app/hooks.slack.com.crt \
 node:22-alpine /app/contract -test.run '^TestResultContract$' -test.v)
for i in {1..30};do if docker exec "$server" test -s /tmp/input.json 2>/dev/null;then break;fi;sleep 0.3;done
docker exec "$server" node client.mjs || { docker logs "$server";docker logs "$mock"; exit 1; }
[[ "$(docker exec "$mock" cat /tmp/calls)" == 1 ]]
docker exec "$server" touch /tmp/finished
code=$(docker wait "$server")
docker logs "$server"
[[ "$code" == 0 ]]
echo 'Result mTLS -> WatchAlert -> offline Slack mock: one message, one notice record.'
