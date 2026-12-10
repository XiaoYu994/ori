#!/bin/sh
# 冒烟测试：启动 redirector 和 console 两个真实进程，按 docs/api.md 的契约走一遍
# 健康检查、创建、跳转、HEAD、停用和启用、封禁和解封、404、非法参数、过期、路由隔离、
# 访客去重、配额、限流、Dex OIDC 登录（邀请兑现、/me、成员列表、会话创建、CSRF 与登出失效）、
# Webhook 订阅/HMAC 签名/500 重试/全生命周期投递/投递记录、异步邀请邮件与指标，最后检查 SIGTERM 优雅退出。
#
# 由 make smoke 调用；也可以直接 ./scripts/smoke.sh，前提是 bin/redirector、bin/console
# 已构建、测试库已准备。脚本用独立端口、测试库和测试 Redis，不碰本机正在跑的服务和开发库。
set -eu

ROOT=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"

# 有的开发环境给 curl 配了 HTTP 代理，访问 127.0.0.1 也会被转走。冒烟只打本机。
NO_PROXY=127.0.0.1,localhost
no_proxy=$NO_PROXY
export NO_PROXY no_proxy

# make 已经把 .env 导出给子进程；直接运行时自己加载一份。
# 显式传入的 TEST_* 优先于 .env，方便临时指向别的测试库。
explicit_db=${TEST_DATABASE_URL:-}
explicit_redis=${TEST_REDIS_URL:-}
if [ -f .env ]; then
	set -a
	. ./.env
	set +a
fi
if [ -n "$explicit_db" ]; then TEST_DATABASE_URL=$explicit_db; fi
if [ -n "$explicit_redis" ]; then TEST_REDIS_URL=$explicit_redis; fi

REDIRECTOR_LOG=$(mktemp)
CONSOLE_LOG=$(mktemp)
WORKER_LOG=$(mktemp)
TMP=$(mktemp -d)
REDIRECTOR_PID=
CONSOLE_PID=
WORKER_PID=
STUB_PID=
WEBHOOK_STUB_PID=
SMTP_STUB_PID=
SMS_STUB_PID=
OTLP_STUB_PID=
WATCHDOG_PID=

cleanup() {
	# 先停看门狗，避免它在脚本退出后拿旧 PID 去 kill。
	if [ -n "${WATCHDOG_PID:-}" ]; then
		kill "$WATCHDOG_PID" 2>/dev/null || true
		wait "$WATCHDOG_PID" 2>/dev/null || true
	fi
	for pid in "${REDIRECTOR_PID:-}" "${CONSOLE_PID:-}" "${WORKER_PID:-}" "${STUB_PID:-}" "${WEBHOOK_STUB_PID:-}" "${SMTP_STUB_PID:-}" "${SMS_STUB_PID:-}" "${OTLP_STUB_PID:-}"; do
		if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
			kill -TERM "$pid" 2>/dev/null || true
			i=0
			while kill -0 "$pid" 2>/dev/null && [ "$i" -lt 100 ]; do
				i=$((i + 1))
				sleep 0.1
			done
			kill -KILL "$pid" 2>/dev/null || true
		fi
		if [ -n "$pid" ]; then
			wait "$pid" 2>/dev/null || true
		fi
	done
	if [ -n "${SMOKE_LOG_DIR:-}" ]; then
		mkdir -p "$SMOKE_LOG_DIR"
		if [ -s "$REDIRECTOR_LOG" ]; then cp "$REDIRECTOR_LOG" "$SMOKE_LOG_DIR/redirector.log" || true; fi
		if [ -s "$CONSOLE_LOG" ]; then cp "$CONSOLE_LOG" "$SMOKE_LOG_DIR/console.log" || true; fi
		if [ -s "$WORKER_LOG" ]; then cp "$WORKER_LOG" "$SMOKE_LOG_DIR/worker.log" || true; fi
	fi
	rm -f "$REDIRECTOR_LOG" "$CONSOLE_LOG" "$WORKER_LOG"
	rm -rf "$TMP"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

fail() {
	printf 'smoke: %s\n' "$*" >&2
	if [ -s "$REDIRECTOR_LOG" ]; then
		printf '%s\n' '--- redirector log (last 20 lines) ---' >&2
		tail -n 20 "$REDIRECTOR_LOG" >&2
	fi
	if [ -s "$CONSOLE_LOG" ]; then
		printf '%s\n' '--- console log (last 20 lines) ---' >&2
		tail -n 20 "$CONSOLE_LOG" >&2
	fi
	if [ -s "$WORKER_LOG" ]; then
		printf '%s\n' '--- worker log (last 20 lines) ---' >&2
		tail -n 20 "$WORKER_LOG" >&2
	fi
	exit 1
}

assert_eq() { # got want message
	[ "$1" = "$2" ] || fail "$3: got '$1', want '$2'"
}

psql_cmd() { # url [psql args...]
	url=$1
	shift
	if command -v psql >/dev/null 2>&1; then
		psql "$url" "$@"
	else
		docker run --rm -i --network host postgres:17-alpine psql "$url" "$@"
	fi
}

# seed_key 往测试库写入一把固定 API Key，并给它一个独立租户。
# 明文只留在这个脚本里。准备脚本会清掉租户表，所以每次冒烟都要重新种，
# 不能提前写进迁移。
seed_key() { # tenant-name key
	name=$1
	key=$2
	hash=$(printf '%s' "$key" | sha256sum | awk '{print $1}')
	psql_cmd "$TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -q <<SQL || fail "写入冒烟 API Key 失败: $name"
INSERT INTO tenants (name)
SELECT '${name}'
WHERE NOT EXISTS (
    SELECT 1 FROM api_keys WHERE key_hash = decode('${hash}', 'hex')
);
INSERT INTO api_keys (tenant_id, key_hash, scopes)
SELECT t.id, decode('${hash}', 'hex'), ARRAY['links:read', 'links:write', 'stats:read']
FROM tenants t
WHERE t.name = '${name}'
  AND NOT EXISTS (SELECT 1 FROM api_keys WHERE key_hash = decode('${hash}', 'hex'))
ORDER BY t.id
LIMIT 1;
SQL
}

# request 用冒烟租户的密钥发请求，状态码写到 stdout，
# 响应体和响应头分别放进 $TMP/body、$TMP/headers。
request() { # base method path [json]
	request_as "$SMOKE_API_KEY" "$@"
}

# request_as 用指定密钥发请求，用来验证租户隔离。
request_as() { # key base method path [json]
	key=$1
	base=$2
	method=$3
	path=$4
	body=${5:-}
	if [ -n "$body" ]; then
		curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
			-X "$method" -H 'Content-Type: application/json' \
			-H "Authorization: Bearer $key" \
			-d "$body" "$base$path"
	else
		curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
			-X "$method" -H "Authorization: Bearer $key" "$base$path"
	fi
}

# request_redirect 发一次带 Referer/User-Agent 的跳转，用来验证点击元数据。
# 和上面两个 helper 共用输出文件、超时和 NO_PROXY 设置。
request_redirect() { # base path referer user-agent
	curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
		-H "Referer: $3" -A "$4" "$1$2"
}

header() { # name
	grep -i "^$1:" "$TMP/headers" | head -n 1 | sed 's/^[^:]*:[[:space:]]*//' | tr -d '\r'
}

random_code() {
	# 8 位 Base62，和服务的短码格式一致。
	LC_ALL=C tr -dc '0-9A-Za-z' </dev/urandom | head -c 8
}

# wait_ready 等一个进程的 healthz 就绪，最多 15 秒。进程提前退出时把日志带出来。
wait_ready() { # base pid name
	base=$1
	pid=$2
	name=$3
	i=0
	while ! curl -fsS --max-time 1 "$base/healthz" >/dev/null 2>&1; do
		if ! kill -0 "$pid" 2>/dev/null; then
			fail "$name 启动后立即退出"
		fi
		i=$((i + 1))
		[ "$i" -ge 150 ] && fail "$name 15 秒内没有就绪"
		sleep 0.1
	done
	# healthz 可能打到遗留的旧进程；确认本次启动的进程仍然活着。
	if ! kill -0 "$pid" 2>/dev/null; then
		fail "$name 启动后退出（端口可能被旧进程占用）"
	fi
}

[ -x bin/redirector ] || fail 'bin/redirector 不存在，先运行 make build'
[ -x bin/console ] || fail 'bin/console 不存在，先运行 make build'
[ -x bin/migrate ] || fail 'bin/migrate 不存在，先运行 make build'
CONSOLE_BIN=${CONSOLE_BIN:-./bin/console}
[ -x "$CONSOLE_BIN" ] || fail "$CONSOLE_BIN 不存在"

# 隔离宿主机 .env / config.yaml 中的覆盖项，仅保留数据库连接与测试 Redis。
unset ORI_CONFIG ORI_ENV ADDR OPS_ADDR CONSOLE_ADDR CONSOLE_OPS_ADDR WORKER_ADDR \
	PUBLIC_HOSTS LOG_LEVEL LOG_FORMAT DRAIN_DELAY TRUSTED_PROXIES OTEL_EXPORTER_OTLP_ENDPOINT \
	FEATURE_ANALYTICS FEATURE_RISK_SCAN DEMO_MODE ALLOW_DEMO_IN_PRODUCTION DEMO_RESET_INTERVAL \
	OIDC_CLIENT_SECRET GITHUB_CLIENT_SECRET SMS_WEBHOOK_TOKEN WEBHOOK_SECRET_KEY \
	SMTP_PASSWORD RISK_GSB_API_KEY RISK_LLM_API_KEY \
	KAFKA_BROKERS CLICKHOUSE_URL KAFKA_CLICKS_TOPIC KAFKA_CONSUMER_GROUP \
	OLAP_BATCH_SIZE OLAP_FLUSH_INTERVAL

# 只允许打在测试库和测试 Redis 上，避免把冒烟数据写进开发库。
[ -n "${TEST_DATABASE_URL:-}" ] || fail 'TEST_DATABASE_URL 未设置，冒烟只允许使用测试库'
[ -n "${TEST_REDIS_URL:-}" ] || fail 'TEST_REDIS_URL 未设置'
DATABASE_URL=$TEST_DATABASE_URL
REDIS_URL=$TEST_REDIS_URL
export DATABASE_URL REDIS_URL

redirector_addr=${SMOKE_REDIRECTOR_ADDR:-127.0.0.1:18080}
redirector_ops_addr=${SMOKE_REDIRECTOR_OPS_ADDR:-127.0.0.1:19090}
console_addr=${SMOKE_CONSOLE_ADDR:-127.0.0.1:18081}
console_ops_addr=${SMOKE_CONSOLE_OPS_ADDR:-127.0.0.1:19091}
worker_addr=${SMOKE_WORKER_ADDR:-127.0.0.1:18082}
risk_stub_port=${SMOKE_RISK_STUB_PORT:-18089}
webhook_stub_port=${SMOKE_WEBHOOK_STUB_PORT:-18090}
smtp_stub_port=${SMOKE_SMTP_STUB_PORT:-18091}
sms_stub_port=${SMOKE_SMS_STUB_PORT:-18092}
otlp_stub_port=${SMOKE_OTLP_STUB_PORT:-18093}
REDIRECTOR_BASE=http://$redirector_addr
REDIRECTOR_OPS_BASE=http://$redirector_ops_addr
CONSOLE_BASE=http://$console_addr
CONSOLE_OPS_BASE=http://$console_ops_addr
WORKER_BASE=http://$worker_addr
RISK_STUB_HOST=127.0.0.1:$risk_stub_port
WEBHOOK_STUB_HOST=127.0.0.1:$webhook_stub_port
SMS_STUB_HOST=127.0.0.1:$sms_stub_port
SMOKE_OTLP_ENDPOINT=http://127.0.0.1:$otlp_stub_port
SMOKE_TRACE_ID=4bf92f3577b34da6a3ce929d0e0e4736
SMOKE_TRACEPARENT="00-${SMOKE_TRACE_ID}-00f067aa0ba902b7-01"
SMOKE_SMS_TOKEN=smoke-sms-token
SMOKE_WEBHOOK_KEY=00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff
# redirector 没有盐会拒绝启动。CI 从 .env.example 生成 .env，本机可能还没配。
VISITOR_SALT=${VISITOR_SALT:-smoke-visitor-salt}
export VISITOR_SALT

# 冒烟只让 console 连接本地 Dex 测试提供方（回调由 console.public_url 自动推导）。
SMOKE_OIDC_ISSUER=${SMOKE_OIDC_ISSUER:-http://127.0.0.1:5556/dex}
SMOKE_OIDC_CLIENT_ID=${SMOKE_OIDC_CLIENT_ID:-ori-console}
SMOKE_OIDC_CLIENT_SECRET=${SMOKE_OIDC_CLIENT_SECRET:-ori-console-secret}
SMOKE_OIDC_USER_EMAIL=${SMOKE_OIDC_USER_EMAIL:-alice@example.com}
SMOKE_OIDC_USER_PASSWORD=${SMOKE_OIDC_USER_PASSWORD:-password}

curl -fsS --max-time 5 "$SMOKE_OIDC_ISSUER/.well-known/openid-configuration" >/dev/null 2>&1 \
	|| fail "OIDC 服务不可达: $SMOKE_OIDC_ISSUER（使用项目自带 compose 时先运行 make deps-up）"

# 64 位小写十六进制。只存在于测试库，和开发库无关。
SMOKE_API_KEY=orik_00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff
SMOKE_OTHER_KEY=orik_ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100
seed_key smoke "$SMOKE_API_KEY"
seed_key smoke-other "$SMOKE_OTHER_KEY"
# 主体阶段一次发出几十个管理请求，默认的 10/s 桶会在中途 429。
# 先调高，最后的 rate limit 段再临时改成 1/s 验证限制本身，然后恢复到这个值。
psql_cmd "$TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -q -c \
	"UPDATE tenants SET rate_limit_per_second = 100 WHERE id = (SELECT min(id) FROM tenants WHERE name = 'smoke')" \
	|| fail '调高冒烟租户限流失败'

# 为冒烟构造最小前端构建目录，顺带验证 console 的 WEB_DIST_DIR 托管与路由隔离。
mkdir -p "$TMP/webdist"
printf '%s\n' '<!doctype html><html><body>smoke-web-console</body></html>' >"$TMP/webdist/index.html"

# 本地 HTTP 短信网关桩：校验 Bearer 令牌并把收到的验证码 JSON 落盘供冒烟读取。
cat >"$TMP/sms_stub.py" <<'EOF'
import http.server
import json
import sys

port = int(sys.argv[1])
expected_token = sys.argv[2]
out_path = sys.argv[3]


class SMSHandler(http.server.BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        pass

    def do_GET(self):
        if self.path == "/health":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        self.send_response(404)
        self.end_headers()

    def do_POST(self):
        if self.path != "/send":
            self.send_response(404)
            self.end_headers()
            return
        if self.headers.get("Authorization") != f"Bearer {expected_token}":
            self.send_response(401)
            self.end_headers()
            return
        length = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(length)
        payload = json.loads(body.decode("utf-8"))
        with open(out_path, "a", encoding="utf-8") as f:
            f.write(json.dumps(payload) + "\n")
            f.flush()
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'{"ok":true}')


class Server(http.server.ThreadingHTTPServer):
    allow_reuse_address = True


Server(("127.0.0.1", port), SMSHandler).serve_forever()
EOF

: >"$TMP/sms_messages.jsonl"
python3 "$TMP/sms_stub.py" "$sms_stub_port" "$SMOKE_SMS_TOKEN" "$TMP/sms_messages.jsonl" >"$TMP/sms_stub.log" 2>&1 &
SMS_STUB_PID=$!
i=0
while ! curl -fsS --max-time 1 "http://$SMS_STUB_HOST/health" >/dev/null 2>&1; do
	kill -0 "$SMS_STUB_PID" 2>/dev/null || fail '本地 SMS 接收桩启动失败'
	i=$((i + 1))
	[ "$i" -ge 50 ] && fail '本地 SMS 接收桩 5 秒内未就绪'
	sleep 0.1
done

# 本地 OTLP/HTTP 接收桩：记录三进程导出的路径、载荷长度及识别到的 service.name，供停机后校验。
cat >"$TMP/otlp_stub.py" <<'EOF'
import http.server
import json
import sys

port = int(sys.argv[1])
out_path = sys.argv[2]


class OTLPHandler(http.server.BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        pass

    def do_GET(self):
        if self.path == "/health":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        self.send_response(404)
        self.end_headers()

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(length)
        services = []
        if b"redirector" in body:
            services.append("redirector")
        if b"console-worker" in body:
            services.append("console-worker")
        if b"console" in body.replace(b"console-worker", b""):
            services.append("console")
        with open(out_path, "a", encoding="utf-8") as f:
            f.write(json.dumps({"path": self.path, "bytes": len(body), "services": services}) + "\n")
            f.flush()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(b"{}")


class Server(http.server.ThreadingHTTPServer):
    allow_reuse_address = True


Server(("127.0.0.1", port), OTLPHandler).serve_forever()
EOF

: >"$TMP/otlp_requests.jsonl"
python3 "$TMP/otlp_stub.py" "$otlp_stub_port" "$TMP/otlp_requests.jsonl" >"$TMP/otlp_stub.log" 2>&1 &
OTLP_STUB_PID=$!
i=0
while ! curl -fsS --max-time 1 "http://127.0.0.1:$otlp_stub_port/health" >/dev/null 2>&1; do
	kill -0 "$OTLP_STUB_PID" 2>/dev/null || fail '本地 OTLP 接收桩启动失败'
	i=$((i + 1))
	[ "$i" -ge 50 ] && fail '本地 OTLP 接收桩 5 秒内未就绪'
	sleep 0.1
done

cat >"$TMP/smoke.yaml" <<EOF
features:
  analytics: true
  risk_scan: true
log:
  level: info
  format: json
tracing:
  endpoint: $SMOKE_OTLP_ENDPOINT
  sample_rate: 1.0
console:
  public_url: $CONSOLE_BASE
  web_dist_dir: $TMP/webdist
  auth:
    oidc:
      issuer: $SMOKE_OIDC_ISSUER
      client_id: $SMOKE_OIDC_CLIENT_ID
    phone_otp:
      provider: webhook
      webhook_url: http://$SMS_STUB_HOST/send
      cooldown: 60s
    email_otp:
      provider: smtp
      cooldown: 60s
worker:
  poll_interval: 50ms
  risk:
    host_rate_limit: 100
    blocked_keywords:
      smoke-phish-marker: phishing
  webhook:
    host_rate_limit: 100
    retry_base_delay: 200ms
    retry_max_delay: 500ms
smtp:
  host: 127.0.0.1
  port: $smtp_stub_port
  from: noreply@ori.local
  tls_mode: none
EOF

echo 'smoke: version'
./bin/redirector --version >"$TMP/version_redirector.txt" || fail 'redirector --version 失败'
grep -Fq 'redirector ' "$TMP/version_redirector.txt" || fail "redirector --version 输出异常: $(cat "$TMP/version_redirector.txt")"
"$CONSOLE_BIN" version >"$TMP/version_console.txt" || fail 'console version 失败'
grep -Fq 'console ' "$TMP/version_console.txt" || fail "console version 输出异常: $(cat "$TMP/version_console.txt")"
if ./bin/console serve --allow-test-host 127.0.0.1:18089 >"$TMP/prod_allowtest_serve.txt" 2>&1; then
	fail '正式版 ./bin/console serve 不应支持 --allow-test-host'
fi
if ./bin/console worker --allow-test-host 127.0.0.1:18089 >"$TMP/prod_allowtest_worker.txt" 2>&1; then
	fail '正式版 ./bin/console worker 不应支持 --allow-test-host'
fi
./bin/migrate --version >"$TMP/version_migrate.txt" || fail 'migrate --version 失败'
grep -Fq 'migrate ' "$TMP/version_migrate.txt" || fail "migrate --version 输出异常: $(cat "$TMP/version_migrate.txt")"
( cd "$TMP" && "$ROOT/bin/migrate" version -database "$TEST_DATABASE_URL" ) >"$TMP/migrate_cwd.txt" \
	|| fail '在仓库目录外执行 migrate version 失败'
grep -Fq 'schema version: ' "$TMP/migrate_cwd.txt" || fail "migrate version 输出异常: $(cat "$TMP/migrate_cwd.txt")"

echo 'smoke: config dump'
OIDC_CLIENT_SECRET=$SMOKE_OIDC_CLIENT_SECRET \
SMS_WEBHOOK_TOKEN=$SMOKE_SMS_TOKEN \
WEBHOOK_SECRET_KEY=$SMOKE_WEBHOOK_KEY \
	"$CONSOLE_BIN" config dump --config "$TMP/smoke.yaml" >"$TMP/config_dump.json" \
	|| fail 'console config dump 失败'
for secret in "$SMOKE_OIDC_CLIENT_SECRET" "$SMOKE_SMS_TOKEN" "$SMOKE_WEBHOOK_KEY"; do
	if grep -Fq "$secret" "$TMP/config_dump.json"; then
		fail "console config dump 泄露了敏感密钥"
	fi
done
grep -Fq '[REDACTED]' "$TMP/config_dump.json" || fail "console config dump 缺少脱敏标记: $(cat "$TMP/config_dump.json")"

export ORI_CONFIG="$TMP/smoke.yaml"

# 前缀赋值只影响这一条命令，覆盖监听地址与各服务密钥。
ADDR=$redirector_addr \
OPS_ADDR=$redirector_ops_addr \
	./bin/redirector --config "$TMP/smoke.yaml" >"$REDIRECTOR_LOG" 2>&1 &
REDIRECTOR_PID=$!
CONSOLE_ADDR=$console_addr \
CONSOLE_OPS_ADDR=$console_ops_addr \
OIDC_CLIENT_SECRET=$SMOKE_OIDC_CLIENT_SECRET \
SMS_WEBHOOK_TOKEN=$SMOKE_SMS_TOKEN \
WEBHOOK_SECRET_KEY=$SMOKE_WEBHOOK_KEY \
	"$CONSOLE_BIN" serve --config "$TMP/smoke.yaml" --allow-test-host "$WEBHOOK_STUB_HOST" --allow-test-host "$SMS_STUB_HOST" >"$CONSOLE_LOG" 2>&1 &
CONSOLE_PID=$!

wait_ready "$REDIRECTOR_OPS_BASE" "$REDIRECTOR_PID" redirector
wait_ready "$CONSOLE_OPS_BASE" "$CONSOLE_PID" console

echo 'smoke: healthz'
for base in "$REDIRECTOR_OPS_BASE" "$CONSOLE_OPS_BASE"; do
	status=$(request "$base" GET /healthz)
	assert_eq "$status" 200 "GET $base/healthz 状态码"
	assert_eq "$(cat "$TMP/body")" 'ok' "GET $base/healthz 响应体"
done

echo 'smoke: readyz'
for base in "$REDIRECTOR_OPS_BASE" "$CONSOLE_OPS_BASE"; do
	status=$(request "$base" GET /readyz)
	assert_eq "$status" 200 "GET $base/readyz 状态码"
	assert_eq "$(cat "$TMP/body")" 'ok' "GET $base/readyz 响应体"
done

echo 'smoke: ops isolation'
for base in "$REDIRECTOR_BASE" "$CONSOLE_BASE"; do
	for ep in /healthz /readyz /metrics; do
		status=$(request "$base" GET "$ep")
		assert_eq "$status" 404 "业务端口不应暴露 $base$ep"
	done
done

echo 'smoke: unauthorized'
status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d '{"url":"https://example.com/no-key"}' "$CONSOLE_BASE/api/v1/links")
assert_eq "$status" 401 '没有 API Key 的创建'
grep -q '"code":"UNAUTHORIZED"' "$TMP/body" || fail "401 响应体缺少 UNAUTHORIZED: $(cat "$TMP/body")"
! grep -q '"error":' "$TMP/body" || fail "401 响应体不应含旧 error 字段: $(cat "$TMP/body")"

echo 'smoke: create'
url="https://example.com/smoke-$$-$(date +%s)"
status=$(request "$CONSOLE_BASE" POST /api/v1/links "{\"url\":\"$url\"}")
assert_eq "$status" 201 'POST /api/v1/links 状态码'
location=$(header Location)
case "$location" in
	/r/*) ;;
	*) fail "Location 格式不对: $location" ;;
esac
code=${location#/r/}
grep -q "\"code\":\"$code\"" "$TMP/body" || fail '创建响应里没有 code'
grep -q "\"url\":\"$url\"" "$TMP/body" || fail '创建响应里没有 url'

echo 'smoke: redirect'
# 固定 User-Agent，后面两次 Chrome 跳转才能和这一次分成两个访客。
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-A 'smoke-client-a' "$REDIRECTOR_BASE/r/$code")
assert_eq "$status" 302 'GET /r/{code} 状态码'
assert_eq "$(header Location)" "$url" '跳转 Location'

echo 'smoke: idempotency key'
idem_key="smoke-idem-$$-$(date +%s)"
idem_payload="{\"url\":\"https://example.com/idem-$$\"}"
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H "Authorization: Bearer $SMOKE_API_KEY" -H 'Content-Type: application/json' \
	-H "Idempotency-Key: $idem_key" -d "$idem_payload" "$CONSOLE_BASE/api/v1/links")
assert_eq "$status" 201 '首次携带 Idempotency-Key 创建短链'
idem_first_loc=$(header Location)
case "$idem_first_loc" in
	/r/*) ;;
	*) fail "幂等创建 Location 格式不对: $idem_first_loc" ;;
esac
idem_first_code=${idem_first_loc#/r/}
assert_eq "$(header Idempotency-Replayed)" '' '首次幂等创建不应带 Idempotency-Replayed'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H "Authorization: Bearer $SMOKE_API_KEY" -H 'Content-Type: application/json' \
	-H "Idempotency-Key: $idem_key" -d "$idem_payload" "$CONSOLE_BASE/api/v1/links")
assert_eq "$status" 201 '同 Idempotency-Key 同载荷重放状态码'
assert_eq "$(header Idempotency-Replayed)" 'true' '同 Idempotency-Key 重放应返回 Idempotency-Replayed: true'
assert_eq "$(header Location)" "$idem_first_loc" '重放响应 Location 应与首次一致'
grep -q "\"code\":\"$idem_first_code\"" "$TMP/body" || fail "重放响应短码不一致: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H "Authorization: Bearer $SMOKE_API_KEY" -H 'Content-Type: application/json' \
	-H "Idempotency-Key: $idem_key" -d '{"url":"https://example.com/idem-different"}' "$CONSOLE_BASE/api/v1/links")
assert_eq "$status" 422 '同 Idempotency-Key 不同载荷应返回 422'
grep -q '"code":"IDEMPOTENCY_KEY_REUSED"' "$TMP/body" || fail "422 幂等键冲突响应体不对: $(cat "$TMP/body")"

echo 'smoke: route isolation'
status=$(request "$CONSOLE_BASE" GET "/r/$code")
assert_eq "$status" 404 'console 不应提供跳转路由'
status=$(request "$CONSOLE_BASE" GET "/api/v1/does-not-exist")
assert_eq "$status" 404 'console 未知 /api/* 不应回退到 SPA'
status=$(request "$CONSOLE_BASE" GET "/")
assert_eq "$status" 200 'console WEB_DIST_DIR 首页'
grep -q 'smoke-web-console' "$TMP/body" || fail 'console 首页未返回 index.html'
status=$(request "$REDIRECTOR_BASE" POST /api/v1/links '{"url":"https://example.com/isolated"}')
assert_eq "$status" 404 'redirector 不应提供管理路由'

echo 'smoke: head'
status=$(curl -sS --max-time 10 -I -o /dev/null -w '%{http_code}' "$REDIRECTOR_BASE/r/$code")
assert_eq "$status" 302 'HEAD /r/{code} 状态码'

echo 'smoke: disable and enable'
status=$(request "$CONSOLE_BASE" PATCH "/api/v1/links/$code" '{"disabled":true}')
assert_eq "$status" 200 'PATCH disabled=true 状态码'
grep -q '"status":"disabled"' "$TMP/body" || fail '停用响应里的 status 不是 disabled'
grep -q '"disabled_at"' "$TMP/body" || fail '停用响应里没有 disabled_at'
status=$(request "$REDIRECTOR_BASE" GET "/r/$code")
assert_eq "$status" 404 '停用后跳转'
status=$(request "$CONSOLE_BASE" GET "/api/v1/links/$code")
assert_eq "$status" 200 '停用后详情'
grep -q '"status":"disabled"' "$TMP/body" || fail '停用后详情的 status 不是 disabled'
status=$(request "$CONSOLE_BASE" PATCH "/api/v1/links/$code" '{"disabled":false}')
assert_eq "$status" 200 'PATCH disabled=false 状态码'
grep -q '"status":"active"' "$TMP/body" || fail '启用后 status 不是 active'
if grep -q '"disabled_at"' "$TMP/body"; then
	fail '启用后响应里仍然有 disabled_at'
fi
# HEAD 同样走跳转路径，但不记点击，不影响后面按点击数的统计断言。
status=$(curl -sS --max-time 10 -I -o /dev/null -w '%{http_code}' "$REDIRECTOR_BASE/r/$code")
assert_eq "$status" 302 '启用后跳转'

echo 'smoke: ban and unban'
./bin/console link ban --code "$code" --reason phishing || fail 'console link ban 失败'
status=$(request "$REDIRECTOR_BASE" GET "/r/$code")
assert_eq "$status" 404 '封禁后跳转'
status=$(request "$CONSOLE_BASE" GET "/api/v1/links/$code")
assert_eq "$status" 200 '封禁后详情'
grep -q '"status":"banned"' "$TMP/body" || fail '封禁后详情的 status 不是 banned'
grep -q '"ban_reason":"phishing"' "$TMP/body" || fail '封禁后详情里没有 ban_reason'
status=$(request "$CONSOLE_BASE" PATCH "/api/v1/links/$code" '{"url":"https://example.com/banned"}')
assert_eq "$status" 403 '被封禁链接的 PATCH'
grep -q '"code":"LINK_BANNED"' "$TMP/body" || fail "被封禁链接 PATCH 的响应体不对: $(cat "$TMP/body")"
grep -q '"message":' "$TMP/body" || fail "被封禁链接 PATCH 的响应体缺少 message: $(cat "$TMP/body")"
status=$(request "$CONSOLE_BASE" DELETE "/api/v1/links/$code")
assert_eq "$status" 403 '被封禁链接的 DELETE'
./bin/console link unban --code "$code" || fail 'console link unban 失败'
# HEAD 不记点击，后面按点击数的统计断言仍然成立。
status=$(curl -sS --max-time 10 -I -o /dev/null -w '%{http_code}' "$REDIRECTOR_BASE/r/$code")
assert_eq "$status" 302 '解封后跳转'

echo 'smoke: not found'
status=$(request "$REDIRECTOR_BASE" GET "/r/$(random_code)")
assert_eq "$status" 404 '不存在的短码'
grep -q '"code":"LINK_NOT_FOUND"' "$TMP/body" || fail "404 响应体缺少 LINK_NOT_FOUND: $(cat "$TMP/body")"
grep -q '"message":' "$TMP/body" || fail "404 响应体缺少 message: $(cat "$TMP/body")"

echo 'smoke: invalid url'
status=$(request "$CONSOLE_BASE" POST /api/v1/links '{"url":"ftp://example.com"}')
assert_eq "$status" 400 '非法 URL'
grep -q '"code":"INVALID_URL"' "$TMP/body" || fail "400 响应体缺少 INVALID_URL: $(cat "$TMP/body")"
grep -q '"field":"url"' "$TMP/body" || fail "400 响应体缺少 field=url: $(cat "$TMP/body")"
! grep -q '"error":' "$TMP/body" || fail "400 响应体不应含旧 error 字段: $(cat "$TMP/body")"

echo 'smoke: admin list and detail'
status=$(request "$CONSOLE_BASE" GET "/api/v1/links?limit=10")
assert_eq "$status" 200 'GET /api/v1/links 状态码'
grep -q "\"code\":\"$code\"" "$TMP/body" || fail '列表里没有刚创建的短码'
grep -q '"clicks_today"' "$TMP/body" || fail '列表项没有 clicks_today'
status=$(request "$CONSOLE_BASE" GET "/api/v1/links/$code")
assert_eq "$status" 200 'GET /api/v1/links/{code} 状态码'
grep -q "\"code\":\"$code\"" "$TMP/body" || fail '详情里没有 short code'
grep -q '"created_at"' "$TMP/body" || fail '详情里没有 created_at'
grep -q '"clicks"' "$TMP/body" || fail '详情里没有 clicks'

echo 'smoke: tenant isolation'
status=$(request_as "$SMOKE_OTHER_KEY" "$CONSOLE_BASE" GET "/api/v1/links/$code")
assert_eq "$status" 404 '其他租户查询详情'
status=$(request_as "$SMOKE_OTHER_KEY" "$CONSOLE_BASE" DELETE "/api/v1/links/$code")
assert_eq "$status" 404 '其他租户删除链接'
status=$(request "$CONSOLE_BASE" GET "/api/v1/links/$code")
assert_eq "$status" 200 '其他租户的删除不应影响链接'

echo 'smoke: api key scopes'
smoke_tenant_id=$(psql_cmd "$TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -Atc \
	"SELECT min(id) FROM tenants WHERE name = 'smoke'") || fail '查询冒烟租户 ID 失败'
readonly_out=$(./bin/console key issue --tenant "$smoke_tenant_id" --scope links:read) || fail '签发只读 API Key 失败'
readonly_key=$(printf '%s\n' "$readonly_out" | awk '/^api_key: /{print $2}')
[ -n "$readonly_key" ] || fail "无法解析只读 API Key: $readonly_out"
printf '%s\n' "$readonly_out" | grep -q '^scopes: links:read$' || fail "只读 API Key scopes 输出不对: $readonly_out"
status=$(request_as "$readonly_key" "$CONSOLE_BASE" GET "/api/v1/links/$code")
assert_eq "$status" 200 'links:read 密钥查询详情'
status=$(request_as "$readonly_key" "$CONSOLE_BASE" POST /api/v1/links '{"url":"https://example.com/scoped-deny"}')
assert_eq "$status" 403 'links:read 密钥创建链接应被拒绝'
grep -q '"code":"FORBIDDEN"' "$TMP/body" || fail "无权限响应体不对: $(cat "$TMP/body")"
status=$(request_as "$readonly_key" "$CONSOLE_BASE" GET "/api/v1/links/$code/stats")
assert_eq "$status" 403 'links:read 密钥查询统计应被拒绝'
write_out=$(./bin/console key issue --tenant "$smoke_tenant_id" --scope links:write) || fail '签发只写 API Key 失败'
write_key=$(printf '%s\n' "$write_out" | awk '/^api_key: /{print $2}')
[ -n "$write_key" ] || fail "无法解析只写 API Key: $write_out"
status=$(request_as "$write_key" "$CONSOLE_BASE" PATCH "/api/v1/links/$code" '{"disabled":false}')
assert_eq "$status" 204 'links:write 密钥修改不返回链接'
if [ -s "$TMP/body" ]; then
	fail "links:write 的 PATCH 不应返回响应体: $(cat "$TMP/body")"
fi
status=$(request_as "$write_key" "$CONSOLE_BASE" GET "/api/v1/links/$code")
assert_eq "$status" 403 'links:write 密钥查询详情应被拒绝'
status=$(request_as "$write_key" "$CONSOLE_BASE" GET /api/v1/events)
assert_eq "$status" 403 'links:write 密钥订阅 SSE 应被拒绝'

echo 'smoke: update and cache write-through'
newurl="https://example.com/smoke-updated-$$-$(date +%s)"
status=$(request "$CONSOLE_BASE" PATCH "/api/v1/links/$code" "{\"url\":\"$newurl\"}")
assert_eq "$status" 200 'PATCH /api/v1/links/{code} 状态码'
grep -q "\"url\":\"$newurl\"" "$TMP/body" || fail 'PATCH 响应里没有新 URL'
status=$(request_redirect "$REDIRECTOR_BASE" "/r/$code" \
	'https://news.ycombinator.com/item?id=1' \
	'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36')
assert_eq "$status" 302 '修改后跳转状态码'
assert_eq "$(header Location)" "$newurl" '修改后跳转 Location（console 应写穿缓存）'

echo 'smoke: visitor dedup'
# 与上一次相同的 IP、UTC 日和 User-Agent，应合成同一个访客。
status=$(request_redirect "$REDIRECTOR_BASE" "/r/$code" \
	'https://news.ycombinator.com/item?id=1' \
	'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36')
assert_eq "$status" 302 '相同客户端再次跳转'

echo 'smoke: qr and bot tracking'
# 带 ?qr=1 的微信 iOS 扫码，302 目标 Location 不得泄露 qr=1；记入独立的 iOS + 微信 + 扫码访客。
status=$(request_redirect "$REDIRECTOR_BASE" "/r/$code?qr=1" \
	'https://poster.example.com/campaign' \
	'Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 MicroMessenger/8.0.40')
assert_eq "$status" 302 '二维码扫码跳转'
assert_eq "$(header Location)" "$newurl" '扫码跳转 Location 不应携带 qr=1'

# 预览机器人只计入总点击、bot_clicks 与 device=bot，不污染独立访客与人类维度。
status=$(request_redirect "$REDIRECTOR_BASE" "/r/$code" \
	'https://bot-preview.example.com/' \
	'WhatsApp/2.23.20.0 A')
assert_eq "$status" 302 '机器人预览跳转'

echo 'smoke: sorting'
for sort in id clicks clicks_today; do
	status=$(request "$CONSOLE_BASE" GET "/api/v1/links?limit=10&sort=$sort")
	assert_eq "$status" 200 "GET /api/v1/links?sort=$sort 状态码"
	grep -q "\"code\":\"$code\"" "$TMP/body" || fail "sort=$sort 的列表里没有短码"
done

echo 'smoke: stats'
# ClickRecorder 每 1 秒或满批写出，等这批点击落库再查统计。
sleep 2
status=$(request "$CONSOLE_BASE" GET "/api/v1/links/$code/stats")
assert_eq "$status" 200 'GET /api/v1/links/{code}/stats 状态码'
# 五次 GET：smoke-client-a 一次，Chrome 两次（同一访客），微信扫码一次，WhatsApp 机器人一次（不计 UV）。
grep -E -q '"total_clicks":5[,}]' "$TMP/body" || fail "统计里 total_clicks 不是 5: $(cat "$TMP/body")"
grep -E -q '"range_bot_clicks":1[,}]' "$TMP/body" || fail "统计里 range_bot_clicks 不是 1: $(cat "$TMP/body")"
grep -E -q '"unique_visitors":3[,}]' "$TMP/body" || fail "统计里 unique_visitors 不是 3: $(cat "$TMP/body")"
grep -q '"last_clicked_at"' "$TMP/body" || fail '统计里没有 last_clicked_at'
grep -q '"referrer":"news.ycombinator.com"' "$TMP/body" || fail '统计里没有 Referer host'
if grep -q '"referrer":"bot-preview.example.com"' "$TMP/body"; then
	fail "机器人流量污染了来源统计: $(cat "$TMP/body")"
fi
grep -q '"countries"' "$TMP/body" || fail '统计里没有 countries'
grep -q '"device":"desktop"' "$TMP/body" || fail '统计里没有桌面设备类别'
grep -q '"device":"bot"' "$TMP/body" || fail '统计里没有机器人设备类别'
grep -q '"os":"ios"' "$TMP/body" || fail '统计里没有 ios 系统类别'
grep -q '"browser":"wechat"' "$TMP/body" || fail '统计里没有 wechat 浏览器类别'
grep -q '"browser":"chrome"' "$TMP/body" || fail '统计里没有 chrome 浏览器类别'
grep -q '"trigger":"qr"' "$TMP/body" || fail '统计里没有 qr 扫码触发方式'
grep -q '"daily_visitors"' "$TMP/body" || fail '统计里没有每日访客'

status=$(request "$CONSOLE_BASE" GET "/api/v1/links/$code/stats?granularity=hour")
assert_eq "$status" 200 'GET /api/v1/links/{code}/stats?granularity=hour 状态码'
grep -q '"granularity":"hour"' "$TMP/body" || fail "小时统计 granularity 不是 hour: $(cat "$TMP/body")"
grep -q '"hourly_clicks"' "$TMP/body" || fail '小时统计里没有 hourly_clicks'
grep -E -q '"range_bot_clicks":1[,}]' "$TMP/body" || fail "小时统计里 range_bot_clicks 不是 1: $(cat "$TMP/body")"

echo 'smoke: org overview'
status=$(request "$CONSOLE_BASE" GET /api/v1/analytics/overview)
assert_eq "$status" 200 'GET /api/v1/analytics/overview 状态码'
grep -E -q '"days":7[,}]' "$TMP/body" || fail "组织概览默认 days 不是 7: $(cat "$TMP/body")"
grep -E -q '"clicks":5[,}]' "$TMP/body" || fail "组织概览 summary.clicks 不是 5: $(cat "$TMP/body")"
grep -E -q '"bot_clicks":1[,}]' "$TMP/body" || fail "组织概览 summary.bot_clicks 不是 1: $(cat "$TMP/body")"
grep -E -q '"unique_visitors":3[,}]' "$TMP/body" || fail "组织概览 summary.unique_visitors 不是 3: $(cat "$TMP/body")"
grep -q "\"code\":\"$code\"" "$TMP/body" || fail "组织概览 top_links 缺少短码 $code: $(cat "$TMP/body")"
grep -q '"value":"news.ycombinator.com"' "$TMP/body" || fail "组织概览 referrers 缺少 news.ycombinator.com: $(cat "$TMP/body")"
grep -q '"value":"bot"' "$TMP/body" || fail "组织概览 devices 缺少 bot 分类: $(cat "$TMP/body")"
grep -q '"daily":\[' "$TMP/body" || fail "组织概览缺少 daily 数组: $(cat "$TMP/body")"
grep -q '"ma7_clicks":' "$TMP/body" || fail "组织概览缺少 ma7_clicks: $(cat "$TMP/body")"
grep -q '"untagged":{' "$TMP/body" || fail "组织概览缺少 untagged 聚合对象: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" GET '/api/v1/analytics/overview?days=30')
assert_eq "$status" 200 'GET /api/v1/analytics/overview?days=30 状态码'
grep -E -q '"days":30[,}]' "$TMP/body" || fail "组织概览 days=30 响应窗口不对: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" GET '/api/v1/analytics/overview?days=14')
assert_eq "$status" 400 'GET /api/v1/analytics/overview?days=14 应返回 400'
grep -q '"code":"INVALID_REQUEST"' "$TMP/body" || fail "组织概览非法 days 错误码不是 INVALID_REQUEST: $(cat "$TMP/body")"
grep -q '"field":"days"' "$TMP/body" || fail "组织概览非法 days 缺少 details.field=days: $(cat "$TMP/body")"

status=$(request_as "$readonly_key" "$CONSOLE_BASE" GET /api/v1/analytics/overview)
assert_eq "$status" 403 'links:read 密钥访问组织概览应被拒绝'

echo 'smoke: delete'
status=$(request "$CONSOLE_BASE" DELETE "/api/v1/links/$code")
assert_eq "$status" 204 'DELETE /api/v1/links/{code} 状态码'
status=$(request "$REDIRECTOR_BASE" GET "/r/$code")
assert_eq "$status" 404 '删除后跳转'
status=$(request "$CONSOLE_BASE" GET "/api/v1/links/$code")
assert_eq "$status" 404 '删除后详情'
status=$(request_as "$SMOKE_OTHER_KEY" "$CONSOLE_BASE" GET "/api/v1/links/$code")
assert_eq "$status" 404 '删除后其他租户详情'

echo 'smoke: expiry'
# GNU date；CI 和 WSL2 都是 Linux。留 3 秒余量，再等 4 秒确保越过到期时刻。
expires_at=$(date -u -d '+3 seconds' '+%Y-%m-%dT%H:%M:%SZ')
status=$(request "$CONSOLE_BASE" POST /api/v1/links "{\"url\":\"https://example.com/expired\",\"expires_at\":\"$expires_at\"}")
assert_eq "$status" 201 '创建带过期时间的链接'
grep -q '"expires_at"' "$TMP/body" || fail '创建响应里没有 expires_at'
location=$(header Location)
expired_code=${location#/r/}
status=$(request "$REDIRECTOR_BASE" GET "/r/$expired_code")
assert_eq "$status" 302 '过期前跳转'
sleep 4
status=$(request "$REDIRECTOR_BASE" GET "/r/$expired_code")
assert_eq "$status" 404 '过期后不跳转'

echo 'smoke: quota'
# 把冒烟租户的配额压到本月已创建数，下一次创建应被拒绝。
# 配额按每月创建数计：删除不返还，跨月（UTC 自然月）才重新从 0 计。
psql_cmd "$TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -q -c \
	"UPDATE tenants SET link_quota = link_usage WHERE id = (SELECT min(id) FROM tenants WHERE name = 'smoke')" \
	|| fail '设置冒烟租户配额失败'
status=$(request "$CONSOLE_BASE" POST /api/v1/links '{"url":"https://example.com/over-quota"}')
assert_eq "$status" 403 '超过本月链接配额'
grep -q '"code":"LINK_QUOTA_EXCEEDED"' "$TMP/body" || fail "配额不足的响应体不对: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" DELETE "/api/v1/links/$expired_code")
assert_eq "$status" 204 '删除链接'
status=$(request "$CONSOLE_BASE" POST /api/v1/links '{"url":"https://example.com/after-delete"}')
assert_eq "$status" 403 '删除链接不返还配额'

# 把用量所属月份改成上个月，创建语句懒重置后应恢复额度。
psql_cmd "$TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -q -c \
	"UPDATE tenants SET link_usage_month = (date_trunc('month', now() AT TIME ZONE 'UTC') - interval '1 month')::date WHERE id = (SELECT min(id) FROM tenants WHERE name = 'smoke')" \
	|| fail '把冒烟租户用量改到上个月失败'
status=$(request "$CONSOLE_BASE" POST /api/v1/links '{"url":"https://example.com/new-month"}')
assert_eq "$status" 201 '跨月后恢复链接配额'
psql_cmd "$TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -q -c \
	"UPDATE tenants SET link_quota = 1000 WHERE id = (SELECT min(id) FROM tenants WHERE name = 'smoke')" \
	|| fail '恢复冒烟租户配额失败'

echo 'smoke: collaboration, optimistic lock, and recycle bin'
collab_url="https://example.com/smoke-collab"
status=$(request "$CONSOLE_BASE" POST /api/v1/links "{\"url\":\"$collab_url\",\"title\":\"  A3Collab-v1  \"}")
assert_eq "$status" 201 '创建带标题短链状态码'
assert_eq "$(header ETag)" '"v1"' '创建响应 ETag'
grep -q '"title":"A3Collab-v1"' "$TMP/body" || fail "创建响应缺少规范化 title: $(cat "$TMP/body")"
grep -q '"version":1' "$TMP/body" || fail "创建响应缺少 version=1: $(cat "$TMP/body")"
collab_loc=$(header Location)
collab_code=${collab_loc#/r/}

status=$(request "$CONSOLE_BASE" GET "/api/v1/links/$collab_code")
assert_eq "$status" 200 'GET 详情状态码'
assert_eq "$(header ETag)" '"v1"' 'GET 详情 ETag'

status=$(request "$CONSOLE_BASE" PATCH "/api/v1/links/$collab_code" '{"title":"A3Collab-v2","expected_version":1}')
assert_eq "$status" 200 '携带正确 expected_version PATCH 状态码'
assert_eq "$(header ETag)" '"v2"' 'PATCH 后 ETag 递增'
grep -q '"version":2' "$TMP/body" || fail "PATCH 后 version 不是 2: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" PATCH "/api/v1/links/$collab_code" '{"url":"https://example.com/stale","expected_version":1}')
assert_eq "$status" 409 '过期 expected_version 返回 409 Conflict'
grep -q '"code":"LINK_VERSION_CONFLICT"' "$TMP/body" || fail "409 响应体不对: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" GET '/api/v1/links?q=A3Collab-v2')
assert_eq "$status" 200 '按标题搜索列表状态码'
grep -q "\"code\":\"$collab_code\"" "$TMP/body" || fail "标题搜索未命中 $collab_code: $(cat "$TMP/body")"

# 未入回收站禁止直接彻底删除。
status=$(request "$CONSOLE_BASE" DELETE "/api/v1/links/$collab_code/permanent")
assert_eq "$status" 404 '活跃短链禁止直接彻底删除'

# 软删除进入回收站：立即停跳，主详情 404，回收站可见，保留 30 天内可恢复。
status=$(request "$CONSOLE_BASE" DELETE "/api/v1/links/$collab_code")
assert_eq "$status" 204 '软删除移入回收站状态码'
status=$(request "$REDIRECTOR_BASE" GET "/r/$collab_code")
assert_eq "$status" 404 '软删除后跳转应 404'
status=$(request "$CONSOLE_BASE" GET '/api/v1/links?trashed=1&status=active')
assert_eq "$status" 400 '回收站传 status 应返回 400'
status=$(request "$CONSOLE_BASE" GET '/api/v1/links?trashed=1&q=A3Collab-v2')
assert_eq "$status" 200 '回收站列表状态码'
grep -q "\"code\":\"$collab_code\"" "$TMP/body" || fail "回收站中缺少 $collab_code: $(cat "$TMP/body")"
grep -q '"deleted_at"' "$TMP/body" || fail "回收站项缺少 deleted_at: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" POST "/api/v1/links/$collab_code/restore")
assert_eq "$status" 200 '回收站恢复状态码'
assert_eq "$(header ETag)" '"v3"' '恢复后 ETag 递增到 v3'
status=$(curl -sS --max-time 10 -I -o /dev/null -w '%{http_code}' "$REDIRECTOR_BASE/r/$collab_code")
assert_eq "$status" 302 '从回收站恢复后跳转恢复 302'

status=$(request "$CONSOLE_BASE" DELETE "/api/v1/links/$collab_code")
assert_eq "$status" 204 '二次软删除状态码'
status=$(request "$CONSOLE_BASE" DELETE "/api/v1/links/$collab_code/permanent")
assert_eq "$status" 204 '彻底删除状态码'
status=$(request "$CONSOLE_BASE" GET '/api/v1/links?trashed=1&q=A3Collab-v2')
assert_eq "$status" 200 '彻底删除后查询回收站状态码'
if grep -q "\"code\":\"$collab_code\"" "$TMP/body"; then
	fail "彻底删除后不应仍出现在回收站: $(cat "$TMP/body")"
fi

echo 'smoke: tags and multi-tag filter'
status=$(request "$CONSOLE_BASE" GET /api/v1/tags)
assert_eq "$status" 200 '初始空标签列表状态码'
grep -q '"items":\[\]' "$TMP/body" || fail "初始标签列表应为空: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" POST /api/v1/tags '{"name":"smoke-a","color":"peach"}')
assert_eq "$status" 201 '创建标签 smoke-a 状态码'
tag_a_id=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])' <"$TMP/body") \
	|| fail "解析标签 smoke-a ID 失败: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" POST /api/v1/tags '{"name":"SMOKE-A","color":"mint"}')
assert_eq "$status" 409 '大小写不敏感重名标签返回 409'

status=$(request "$CONSOLE_BASE" POST /api/v1/tags '{"name":"smoke-b","color":"mint"}')
assert_eq "$status" 201 '创建标签 smoke-b 状态码'
tag_b_id=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])' <"$TMP/body") \
	|| fail "解析标签 smoke-b ID 失败: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" POST /api/v1/links '{"url":"https://example.com/smoke-bad-tag","tag_ids":[999999]}')
assert_eq "$status" 400 '创建短链绑定不存在 tag_id 返回 400'

status=$(request "$CONSOLE_BASE" POST /api/v1/links "{\"url\":\"https://example.com/smoke-tag-ab\",\"tag_ids\":[$tag_a_id,$tag_b_id]}")
assert_eq "$status" 201 '创建带双标签短链状态码'
tag_ab_loc=$(header Location)
tag_ab_code=${tag_ab_loc#/r/}
grep -q '"name":"smoke-a"' "$TMP/body" || fail "双标签短链响应缺少 smoke-a: $(cat "$TMP/body")"
grep -q '"name":"smoke-b"' "$TMP/body" || fail "双标签短链响应缺少 smoke-b: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" POST /api/v1/links "{\"url\":\"https://example.com/smoke-tag-b\",\"tag_ids\":[$tag_b_id]}")
assert_eq "$status" 201 '创建带单标签短链状态码'
tag_b_loc=$(header Location)
tag_b_code=${tag_b_loc#/r/}

status=$(request "$CONSOLE_BASE" GET "/api/v1/links?tag_id=$tag_a_id,$tag_b_id")
assert_eq "$status" 200 '多标签交集筛选状态码'
grep -q "\"code\":\"$tag_ab_code\"" "$TMP/body" || fail "交集筛选缺少双标签短链: $(cat "$TMP/body")"
if grep -q "\"code\":\"$tag_b_code\"" "$TMP/body"; then
	fail "交集筛选不应包含单标签短链: $(cat "$TMP/body")"
fi

status=$(request "$CONSOLE_BASE" GET "/api/v1/links?tag_id=$tag_a_id,$tag_b_id&tag_mode=any")
assert_eq "$status" 200 '多标签并集筛选状态码'
grep -q "\"code\":\"$tag_ab_code\"" "$TMP/body" || fail "并集筛选缺少双标签短链: $(cat "$TMP/body")"
grep -q "\"code\":\"$tag_b_code\"" "$TMP/body" || fail "并集筛选缺少单标签短链: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" PATCH "/api/v1/links/$tag_b_code" "{\"tag_ids\":[$tag_a_id]}")
assert_eq "$status" 200 'PATCH 更新短链标签状态码'
grep -q '"name":"smoke-a"' "$TMP/body" || fail "更新后短链响应缺少 smoke-a: $(cat "$TMP/body")"
if grep -q '"name":"smoke-b"' "$TMP/body"; then
	fail "更新后短链响应不应再包含 smoke-b: $(cat "$TMP/body")"
fi

status=$(request "$CONSOLE_BASE" PATCH "/api/v1/links/$tag_b_code" '{"tag_ids":[]}')
assert_eq "$status" 200 'PATCH 清空短链标签状态码'
python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if not d.get("tags") else 1)' <"$TMP/body" \
	|| fail "清空标签后 tags 应省略或为空: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" PATCH "/api/v1/tags/$tag_a_id" '{"name":"smoke-a-renamed","color":"sky"}')
assert_eq "$status" 200 'PATCH 修改标签名称与颜色状态码'
grep -q '"name":"smoke-a-renamed"' "$TMP/body" || fail "修改标签后缺少新名称: $(cat "$TMP/body")"
grep -q '"color":"sky"' "$TMP/body" || fail "修改标签后缺少新颜色: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" DELETE "/api/v1/tags/$tag_a_id")
assert_eq "$status" 204 '删除标签 smoke-a 状态码'
status=$(curl -sS --max-time 10 -I -o /dev/null -w '%{http_code}' "$REDIRECTOR_BASE/r/$tag_ab_code")
assert_eq "$status" 302 '删除标签后已关联短链仍正常跳转 302'

status=$(request "$CONSOLE_BASE" DELETE "/api/v1/tags/$tag_b_id")
assert_eq "$status" 204 '删除标签 smoke-b 状态码'

tag_audit_actions=$(psql_cmd "$TEST_DATABASE_URL" -At -v ON_ERROR_STOP=1 -c \
	"SELECT string_agg(DISTINCT action, ',') FROM audit_logs WHERE action LIKE 'tag.%'") \
	|| fail '查询标签审计日志失败'
case ",$tag_audit_actions," in
*,tag.create,*) ;;
*) fail "audit_logs 缺少 tag.create: $tag_audit_actions" ;;
esac
case ",$tag_audit_actions," in
*,tag.update,*) ;;
*) fail "audit_logs 缺少 tag.update: $tag_audit_actions" ;;
esac
case ",$tag_audit_actions," in
*,tag.delete,*) ;;
*) fail "audit_logs 缺少 tag.delete: $tag_audit_actions" ;;
esac

echo 'smoke: rate limit'
# 速率 1/s、突发 1：第一次放行，紧接着的第二次应 429 并带 Retry-After。
psql_cmd "$TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -q -c \
	"UPDATE tenants SET rate_limit_per_second = 1 WHERE id = (SELECT min(id) FROM tenants WHERE name = 'smoke')" \
	|| fail '设置冒烟租户限流失败'
status=$(request "$CONSOLE_BASE" POST /api/v1/links '{"url":"https://example.com/rate-limit-1"}')
assert_eq "$status" 201 '限流前的第一次创建'
status=$(request "$CONSOLE_BASE" POST /api/v1/links '{"url":"https://example.com/rate-limit-2"}')
assert_eq "$status" 429 '超过速率限制'
grep -q '"code":"RATE_LIMIT_EXCEEDED"' "$TMP/body" || fail "限流的响应体不对: $(cat "$TMP/body")"
retry_after=$(header Retry-After)
case "$retry_after" in
	''|*[!0-9]*) fail "Retry-After 不是整数秒: '$retry_after'" ;;
esac
[ "$retry_after" -ge 1 ] || fail "Retry-After 小于 1: $retry_after"
psql_cmd "$TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -q -c \
	"UPDATE tenants SET rate_limit_per_second = 100 WHERE id = (SELECT min(id) FROM tenants WHERE name = 'smoke')" \
	|| fail '恢复冒烟租户限流失败'
status=$(request "$CONSOLE_BASE" POST /api/v1/links '{"url":"https://example.com/rate-limit-restored"}')
assert_eq "$status" 201 '限流改回后立即生效'

echo 'smoke: oidc login and session'
./bin/console member invite --tenant "$smoke_tenant_id" --email "$SMOKE_OIDC_USER_EMAIL" --role owner >/dev/null \
	|| fail 'console member invite 失败'

oidc_cookies=$TMP/oidc_cookies.txt
login_meta=$(curl -sS --max-time 10 -L \
	-c "$oidc_cookies" -b "$oidc_cookies" \
	-o "$TMP/dex_login.html" -w '%{http_code} %{url_effective}' \
	"$CONSOLE_BASE/api/v1/auth/oidc/login") || fail '访问 /api/v1/auth/oidc/login 失败'
dex_status=${login_meta%% *}
dex_login_url=${login_meta#* }
assert_eq "$dex_status" 200 'GET /api/v1/auth/oidc/login 跳转 Dex 登录页状态码'
case "$dex_login_url" in
	"$SMOKE_OIDC_ISSUER"/*) ;;
	*) fail "未跳转到 Dex 登录页: $dex_login_url" ;;
esac

status=$(curl -sS --max-time 10 -L \
	-c "$oidc_cookies" -b "$oidc_cookies" \
	-o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	--data-urlencode "login=$SMOKE_OIDC_USER_EMAIL" \
	--data-urlencode "password=$SMOKE_OIDC_USER_PASSWORD" \
	"$dex_login_url") || fail '提交 Dex 登录表单失败'
assert_eq "$status" 200 'OIDC callback 登录状态码'
grep -Fq "\"email\":\"$SMOKE_OIDC_USER_EMAIL\"" "$TMP/body" || fail "OIDC callback 响应体缺少邮箱: $(cat "$TMP/body")"
grep -q 'ori_session' "$oidc_cookies" || fail 'OIDC callback 未写入 ori_session Cookie'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-b "$oidc_cookies" "$CONSOLE_BASE/api/v1/me")
assert_eq "$status" 200 'GET /api/v1/me 状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'GET /api/v1/me Cache-Control'
grep -Fq "\"email\":\"$SMOKE_OIDC_USER_EMAIL\"" "$TMP/body" || fail "GET /api/v1/me 缺少用户邮箱: $(cat "$TMP/body")"
grep -Fq "\"id\":$smoke_tenant_id,\"name\":\"smoke\",\"role\":\"owner\"" "$TMP/body" \
	|| fail "GET /api/v1/me 缺少已兑现组织成员关系: $(cat "$TMP/body")"
oidc_user_id=$(python3 -c "import json; print(json.load(open('$TMP/body'))['user']['id'])")
[ -n "$oidc_user_id" ] || fail "无法解析 OIDC 用户 ID: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$oidc_cookies" "$CONSOLE_BASE/api/v1/members")
assert_eq "$status" 200 'GET /api/v1/members 状态码'
grep -Fq "\"email\":\"$SMOKE_OIDC_USER_EMAIL\"" "$TMP/body" || fail "成员列表缺少已登录用户: $(cat "$TMP/body")"
grep -q '"role":"owner"' "$TMP/body" || fail "成员列表缺少 owner 角色: $(cat "$TMP/body")"

oidc_url="https://example.com/smoke-oidc-$$-$(date +%s)"
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$oidc_cookies" \
	-d "{\"url\":\"$oidc_url\"}" \
	"$CONSOLE_BASE/api/v1/links")
assert_eq "$status" 201 '会话 Cookie 创建短链状态码'
oidc_location=$(header Location)
case "$oidc_location" in
	/r/*) ;;
	*) fail "会话创建短链 Location 格式不对: $oidc_location" ;;
esac
oidc_code=${oidc_location#/r/}
grep -q "\"code\":\"$oidc_code\"" "$TMP/body" || fail '会话创建短链响应体里没有 code'
status=$(curl -sS --max-time 10 -I -o /dev/null -w '%{http_code}' "$REDIRECTOR_BASE/r/$oidc_code")
assert_eq "$status" 302 '会话创建短链后 HEAD 跳转状态码'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-H 'Sec-Fetch-Site: cross-site' \
	-b "$oidc_cookies" \
	-d '{"url":"https://example.com/smoke-csrf"}' \
	"$CONSOLE_BASE/api/v1/links")
assert_eq "$status" 403 '跨站携带会话 Cookie 创建短链应被拒绝'
grep -q '"code":"CSRF_REJECTED"' "$TMP/body" || fail "跨站拒绝响应体不对: $(cat "$TMP/body")"

echo 'smoke: tenant self-service'
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	"$CONSOLE_BASE/api/v1/capabilities")
assert_eq "$status" 200 'GET /api/v1/capabilities 状态码'
grep -Fq '"id":"oidc","kind":"redirect","login_url":"/api/v1/auth/oidc/login"' "$TMP/body" || fail "capabilities 缺少 oidc 登录方式: $(cat "$TMP/body")"
grep -Fq '"link_url":"/api/v1/auth/oidc/link"' "$TMP/body" || fail "capabilities oidc 缺少 link_url: $(cat "$TMP/body")"
grep -Fq '"analytics":true' "$TMP/body" || fail "capabilities 缺少 analytics=true: $(cat "$TMP/body")"
grep -Fq '"webhooks":true' "$TMP/body" || fail "capabilities 缺少 webhooks=true: $(cat "$TMP/body")"
grep -Fq '"risk_scan":true' "$TMP/body" || fail "capabilities 缺少 risk_scan=true: $(cat "$TMP/body")"
grep -Fq '"email":true' "$TMP/body" || fail "capabilities 缺少 email=true: $(cat "$TMP/body")"
grep -Fq '"events":true' "$TMP/body" || fail "capabilities 缺少 events=true: $(cat "$TMP/body")"
grep -Fq '"domains":true' "$TMP/body" || fail "capabilities 缺少 domains=true: $(cat "$TMP/body")"
grep -Fq '"mcp":true' "$TMP/body" || fail "capabilities 缺少 mcp=true: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-b "$oidc_cookies" \
	-d '{"name":"Self Service Org"}' \
	"$CONSOLE_BASE/api/v1/orgs")
assert_eq "$status" 201 'POST /api/v1/orgs 自助建组织状态码'
self_org_id=$(sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p' "$TMP/body")
[ -n "$self_org_id" ] || fail "无法解析新建组织 ID: $(cat "$TMP/body")"
grep -q '"role":"owner"' "$TMP/body" || fail "新建组织响应缺少 owner 角色: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-b "$oidc_cookies" "$CONSOLE_BASE/api/v1/me")
assert_eq "$status" 200 '建组织后 GET /api/v1/me 状态码'
grep -Fq "\"id\":$self_org_id,\"name\":\"Self Service Org\",\"role\":\"owner\"" "$TMP/body" \
	|| fail "GET /api/v1/me 缺少新建组织: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-H "X-Org-ID: $self_org_id" \
	-b "$oidc_cookies" \
	-d '{"email":"bob@example.com","role":"member"}' \
	"$CONSOLE_BASE/api/v1/invitations")
assert_eq "$status" 201 'POST /api/v1/invitations 发起邀请状态码'
self_inv_id=$(sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p' "$TMP/body")
[ -n "$self_inv_id" ] || fail "无法解析邀请 ID: $(cat "$TMP/body")"
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $self_org_id" \
	-b "$oidc_cookies" "$CONSOLE_BASE/api/v1/invitations")
assert_eq "$status" 200 'GET /api/v1/invitations 状态码'
grep -Fq '"email":"bob@example.com"' "$TMP/body" || fail "邀请列表缺少 bob@example.com: $(cat "$TMP/body")"
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X DELETE -H "X-Org-ID: $self_org_id" \
	-b "$oidc_cookies" "$CONSOLE_BASE/api/v1/invitations/$self_inv_id")
assert_eq "$status" 204 'DELETE /api/v1/invitations/{id} 撤销邀请状态码'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-H "X-Org-ID: $self_org_id" \
	-b "$oidc_cookies" \
	-d '{"name":"smoke-ci-key","scopes":["links:read","links:write"]}' \
	"$CONSOLE_BASE/api/v1/api-keys")
assert_eq "$status" 201 'POST /api/v1/api-keys 签发组织 API Key 状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'POST /api/v1/api-keys Cache-Control'
grep -Fq '"name":"smoke-ci-key"' "$TMP/body" || fail "签发响应缺少 name=smoke-ci-key: $(cat "$TMP/body")"
self_key_id=$(sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p' "$TMP/body")
self_api_key=$(sed -n 's/.*"api_key":"\(orik_[0-9a-f]\{64\}\)".*/\1/p' "$TMP/body")
[ -n "$self_key_id" ] && [ -n "$self_api_key" ] || fail "无法解析自助 API Key: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $self_org_id" \
	-b "$oidc_cookies" "$CONSOLE_BASE/api/v1/api-keys")
assert_eq "$status" 200 'GET /api/v1/api-keys 状态码'
grep -Fq "\"id\":$self_key_id" "$TMP/body" || fail "API Key 列表缺少新签发的 key: $(cat "$TMP/body")"
grep -Fq '"name":"smoke-ci-key"' "$TMP/body" || fail "API Key 列表缺少 name=smoke-ci-key: $(cat "$TMP/body")"

status=$(request_as "$self_api_key" "$CONSOLE_BASE" POST /api/v1/links '{"url":"https://example.com/self-service-key"}')
assert_eq "$status" 201 '自助签发的 API Key 创建短链状态码'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $self_org_id" \
	-b "$oidc_cookies" "$CONSOLE_BASE/api/v1/api-keys")
assert_eq "$status" 200 '使用后 GET /api/v1/api-keys 状态码'
grep -Fq '"last_used_at":"' "$TMP/body" || fail "使用后 API Key 列表缺少 last_used_at: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X DELETE -H "X-Org-ID: $self_org_id" \
	-b "$oidc_cookies" "$CONSOLE_BASE/api/v1/api-keys/$self_key_id")
assert_eq "$status" 204 'DELETE /api/v1/api-keys/{id} 吊销 API Key 状态码'

status=$(request_as "$self_api_key" "$CONSOLE_BASE" GET /api/v1/links)
assert_eq "$status" 401 '吊销后的自助 API Key 应返回 401'

echo 'smoke: audit logs'
status=$(request "$CONSOLE_BASE" GET /api/v1/audit-logs)
assert_eq "$status" 403 'API Key 访问 /api/v1/audit-logs 应返回 403'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $self_org_id" \
	-b "$oidc_cookies" "$CONSOLE_BASE/api/v1/audit-logs")
assert_eq "$status" 200 'GET /api/v1/audit-logs 状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'GET /api/v1/audit-logs Cache-Control'
for act in org.create invitation.create invitation.revoke apikey.issue link.create apikey.revoke; do
	grep -Fq "\"action\":\"$act\"" "$TMP/body" || fail "自助组织审计日志缺少动作 $act: $(cat "$TMP/body")"
done

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $self_org_id" \
	-b "$oidc_cookies" "$CONSOLE_BASE/api/v1/audit-logs?action=apikey.issue")
assert_eq "$status" 200 'GET /api/v1/audit-logs?action=apikey.issue 状态码'
grep -Fq '"action":"apikey.issue"' "$TMP/body" || fail "action 筛选未返回 apikey.issue: $(cat "$TMP/body")"
if grep -Fq '"action":"org.create"' "$TMP/body"; then
	fail "action 筛选返回了其他动作: $(cat "$TMP/body")"
fi

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$oidc_cookies" "$CONSOLE_BASE/api/v1/audit-logs?limit=50")
assert_eq "$status" 200 'smoke 租户 GET /api/v1/audit-logs 状态码'
for act in invitation.redeem link.ban link.unban; do
	grep -Fq "\"action\":\"$act\"" "$TMP/body" || fail "smoke 租户审计日志缺少动作 $act: $(cat "$TMP/body")"
done

# 闭环 B2：验证复合游标分页、拒绝旧单整数游标、8 位精确命中与中文 pg_trgm 检索，以及 previous_url 元数据按目标追溯。
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$oidc_cookies" "$CONSOLE_BASE/api/v1/audit-logs?limit=2")
assert_eq "$status" 200 'GET /api/v1/audit-logs?limit=2 状态码'
audit_cursor=$(sed -n 's/.*"next_cursor":"\([^"]*\)".*/\1/p' "$TMP/body")
[ -n "$audit_cursor" ] || fail "GET /api/v1/audit-logs?limit=2 缺少 next_cursor: $(cat "$TMP/body")"
case "$audit_cursor" in
*:*) ;;
*) fail "审计游标不是 <unix_nano>:<id> 复合格式: $audit_cursor" ;;
esac
status=$(curl -sS --max-time 10 -G -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$oidc_cookies" \
	--data-urlencode "limit=2" \
	--data-urlencode "cursor=$audit_cursor" \
	"$CONSOLE_BASE/api/v1/audit-logs")
assert_eq "$status" 200 '审计复合游标翻页状态码'
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$oidc_cookies" "$CONSOLE_BASE/api/v1/audit-logs?cursor=1")
assert_eq "$status" 400 '旧版单整数审计游标应返回 400'
grep -Fq '"code":"INVALID_REQUEST"' "$TMP/body" || fail "旧审计游标 400 响应体不对: $(cat "$TMP/body")"

b2_old_url="https://example.com/smoke-b2-old"
b2_new_url="https://example.com/smoke-b2-new"
status=$(request "$CONSOLE_BASE" POST /api/v1/links "{\"url\":\"$b2_old_url\",\"title\":\"闭环B2中文检索\"}")
assert_eq "$status" 201 '创建 B2 冒烟短链状态码'
b2_loc=$(header Location)
b2_code=${b2_loc#/r/}
status=$(request "$CONSOLE_BASE" GET "/api/v1/links?q=$b2_code")
assert_eq "$status" 200 '8 位精确短码搜索状态码'
grep -Fq "\"code\":\"$b2_code\"" "$TMP/body" || fail "精确短码搜索未命中 $b2_code: $(cat "$TMP/body")"
status=$(curl -sS --max-time 10 -G -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "Authorization: Bearer $SMOKE_API_KEY" \
	--data-urlencode "q=闭环B2中文" \
	"$CONSOLE_BASE/api/v1/links")
assert_eq "$status" 200 '中文 pg_trgm 模糊搜索状态码'
grep -Fq "\"code\":\"$b2_code\"" "$TMP/body" || fail "中文搜索未命中 $b2_code: $(cat "$TMP/body")"
status=$(request "$CONSOLE_BASE" PATCH "/api/v1/links/$b2_code" "{\"url\":\"$b2_new_url\",\"expected_version\":1}")
assert_eq "$status" 200 '修改 B2 短链 URL 状态码'
status=$(curl -sS --max-time 10 -G -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$oidc_cookies" \
	--data-urlencode "target_type=link" \
	--data-urlencode "target_id=$b2_code" \
	--data-urlencode "meta_key=previous_url" \
	--data-urlencode "meta_value=$b2_old_url" \
	"$CONSOLE_BASE/api/v1/audit-logs")
assert_eq "$status" 200 '按目标短链与 previous_url 检索审计日志状态码'
grep -Fq '"action":"link.update"' "$TMP/body" || fail "B2 审计追溯缺少 link.update: $(cat "$TMP/body")"
grep -Fq "\"previous_url\":\"$b2_old_url\"" "$TMP/body" || fail "B2 审计追溯缺少 previous_url: $(cat "$TMP/body")"

# 验证带 ?return_to=/ 的登录回调返回 302 并落到 SPA 首页且写入 ori_session。
return_cookies=$TMP/return_to_cookies.txt
return_meta=$(curl -sS --max-time 10 -L \
	-c "$return_cookies" -b "$return_cookies" \
	-o "$TMP/dex_return.html" -w '%{http_code} %{url_effective}' \
	"$CONSOLE_BASE/api/v1/auth/oidc/login?return_to=/") || fail '访问带 return_to 的 oidc login 失败'
return_dex_url=${return_meta#* }
return_end=$(curl -sS --max-time 10 -L \
	-c "$return_cookies" -b "$return_cookies" \
	-o "$TMP/body" -w '%{http_code} %{url_effective}' \
	--data-urlencode "login=$SMOKE_OIDC_USER_EMAIL" \
	--data-urlencode "password=$SMOKE_OIDC_USER_PASSWORD" \
	"$return_dex_url") || fail '提交 return_to Dex 登录失败'
assert_eq "${return_end%% *}" 200 'return_to=/ 登录后落地首页状态码'
assert_eq "${return_end#* }" "$CONSOLE_BASE/" 'return_to=/ 登录后落地 URL'
grep -q 'smoke-web-console' "$TMP/body" || fail 'return_to=/ 落地页不是 SPA 首页'
grep -q 'ori_session' "$return_cookies" || fail 'return_to=/ 登录后未写入 ori_session'

# 保存登出前的 Cookie 再调登出，用旧 Cookie 重放才能证明服务端已吊销会话。
cp "$oidc_cookies" "$TMP/oidc_cookies_before_logout.txt"
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -b "$oidc_cookies" -c "$oidc_cookies" \
	"$CONSOLE_BASE/api/v1/auth/logout")
assert_eq "$status" 204 'POST /api/v1/auth/logout 状态码'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-b "$TMP/oidc_cookies_before_logout.txt" "$CONSOLE_BASE/api/v1/me")
assert_eq "$status" 401 '登出后重放会话访问 /api/v1/me'
grep -q '"code":"UNAUTHORIZED"' "$TMP/body" || fail "登出后 /me 响应体不是 UNAUTHORIZED: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$TMP/oidc_cookies_before_logout.txt" \
	-d '{"url":"https://example.com/after-logout"}' \
	"$CONSOLE_BASE/api/v1/links")
assert_eq "$status" 401 '登出后重放会话创建短链'
grep -q '"code":"UNAUTHORIZED"' "$TMP/body" || fail "登出后创建短链响应体不是 UNAUTHORIZED: $(cat "$TMP/body")"

echo 'smoke: phone otp login and session'
status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' "$CONSOLE_BASE/api/v1/capabilities")
assert_eq "$status" 200 'GET /api/v1/capabilities 状态码'
grep -Fq '"kind":"phone_otp"' "$TMP/body" || fail "capabilities 缺少 phone_otp 登录方式: $(cat "$TMP/body")"
grep -Fq '"send_code_url":"/api/v1/auth/phone/send-code"' "$TMP/body" || fail "capabilities 缺少 send_code_url: $(cat "$TMP/body")"
grep -Fq '"verify_code_url":"/api/v1/auth/phone/verify"' "$TMP/body" || fail "capabilities 缺少 verify_code_url: $(cat "$TMP/body")"
grep -Fq '"bind_url":"/api/v1/auth/phone/bind"' "$TMP/body" || fail "capabilities 缺少 bind_url: $(cat "$TMP/body")"
grep -Fq '"kind":"email_otp"' "$TMP/body" || fail "capabilities 缺少 email_otp 登录方式: $(cat "$TMP/body")"
grep -Fq '"send_code_url":"/api/v1/auth/email/send-code"' "$TMP/body" || fail "capabilities 缺少 email send_code_url: $(cat "$TMP/body")"
grep -Fq '"verify_code_url":"/api/v1/auth/email/verify"' "$TMP/body" || fail "capabilities 缺少 email verify_code_url: $(cat "$TMP/body")"
grep -Fq '"bind_url":"/api/v1/auth/email/bind"' "$TMP/body" || fail "capabilities 缺少 email bind_url: $(cat "$TMP/body")"

smoke_phone='+8613800138099'
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"phone\":\"$smoke_phone\"}" \
	"$CONSOLE_BASE/api/v1/auth/phone/send-code")
assert_eq "$status" 200 'POST /api/v1/auth/phone/send-code 状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'send-code Cache-Control'
grep -Fq '"cooldown_seconds":60' "$TMP/body" || fail "send-code 缺少 cooldown_seconds: $(cat "$TMP/body")"

# 冷却期内立即重发必须返回 429 并带 Retry-After。
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"phone\":\"$smoke_phone\"}" \
	"$CONSOLE_BASE/api/v1/auth/phone/send-code")
assert_eq "$status" 429 '冷却期内重复发码应返回 429'
otp_retry_after=$(header Retry-After)
case "$otp_retry_after" in
	''|*[!0-9]*) fail "OTP 冷却 Retry-After 不是整数秒: '$otp_retry_after'" ;;
esac
[ "$otp_retry_after" -ge 1 ] || fail "OTP 冷却 Retry-After 小于 1: $otp_retry_after"

smoke_otp_code=$(python3 -c "
import json, sys
with open('$TMP/sms_messages.jsonl', 'r', encoding='utf-8') as f:
    rows = [json.loads(line) for line in f if line.strip()]
for r in reversed(rows):
    if r.get('to') == '$smoke_phone':
        print(r.get('code', ''))
        sys.exit(0)
sys.exit(1)
") || fail "本地 SMS 桩未收到 $smoke_phone 的验证码"
[ "${#smoke_otp_code}" -eq 6 ] || fail "SMS 桩收到的验证码格式非法: $smoke_otp_code"

wrong_otp='000000'
if [ "$smoke_otp_code" = "$wrong_otp" ]; then
	wrong_otp='999999'
fi
status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"phone\":\"$smoke_phone\",\"code\":\"$wrong_otp\"}" \
	"$CONSOLE_BASE/api/v1/auth/phone/verify")
assert_eq "$status" 401 '错误验证码核验应返回 401'

phone_cookies=$TMP/phone_cookies.txt
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-c "$phone_cookies" \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"phone\":\"$smoke_phone\",\"code\":\"$smoke_otp_code\"}" \
	"$CONSOLE_BASE/api/v1/auth/phone/verify")
assert_eq "$status" 200 '正确验证码核验应返回 200'
assert_eq "$(header Cache-Control)" 'no-store' 'verify Cache-Control'
grep -q 'ori_session' "$phone_cookies" || fail '手机号登录成功后未写入 ori_session Cookie'
grep -Fq '"name":"+86****8099"' "$TMP/body" || fail "手机号登录用户展示名未脱敏: $(cat "$TMP/body")"

# 同一验证码不可重放。
status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"phone\":\"$smoke_phone\",\"code\":\"$smoke_otp_code\"}" \
	"$CONSOLE_BASE/api/v1/auth/phone/verify")
assert_eq "$status" 401 '已消费验证码重放应返回 401'

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-b "$phone_cookies" "$CONSOLE_BASE/api/v1/me")
assert_eq "$status" 200 '手机号会话 GET /api/v1/me 状态码'
grep -Fq '"organizations":[]' "$TMP/body" || fail "首次手机号登录用户不应自动加入任何组织: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-b "$phone_cookies" \
	-d '{"name":"phone-smoke-org"}' \
	"$CONSOLE_BASE/api/v1/orgs")
assert_eq "$status" 201 '手机号登录用户自助创建组织状态码'

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -b "$phone_cookies" -c "$phone_cookies" \
	"$CONSOLE_BASE/api/v1/auth/logout")
assert_eq "$status" 204 '手机号会话 POST /api/v1/auth/logout 状态码'

echo 'smoke: async risk scan'
# 先清理前面冒烟段写入的 example.com 待审任务，确保本次风控冒烟完全离线、只访问本地假站点。
psql_cmd "$TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -q -c "DELETE FROM jobs" \
	|| fail '清理冒烟前置 jobs 失败'

mkdir -p "$TMP/stub"
printf '%s\n' '<html>safe landing page</html>' >"$TMP/stub/safe.html"
printf '%s\n' '<html>urgent smoke-phish-marker page</html>' >"$TMP/stub/phish.html"
python3 -m http.server "$risk_stub_port" --bind 127.0.0.1 --directory "$TMP/stub" >"$TMP/stub.log" 2>&1 &
STUB_PID=$!

i=0
while ! curl -fsS --max-time 1 "http://$RISK_STUB_HOST/safe.html" >/dev/null 2>&1; do
	kill -0 "$STUB_PID" 2>/dev/null || fail '本地风控假站点启动失败'
	i=$((i + 1))
	[ "$i" -ge 50 ] && fail '本地风控假站点 5 秒内未就绪'
	sleep 0.1
done

cat <<'EOF' >"$TMP/webhook_stub.py"
import hashlib
import hmac
import json
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

port = int(sys.argv[1])
secret_path = sys.argv[2]
events_path = sys.argv[3]
state_lock = threading.Lock()
seen_created = False


def verify_sig(secret, header, body):
    parts = {}
    for item in header.split(","):
        if "=" in item:
            k, v = item.strip().split("=", 1)
            parts[k.strip()] = v.strip()
    ts = parts.get("t", "")
    v1 = parts.get("v1", "")
    if not ts or not v1 or not secret:
        return False
    expected = hmac.new(secret.encode("utf-8"), f"{ts}.".encode("utf-8") + body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(v1, expected)


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/health":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        self.send_response(404)
        self.end_headers()

    def do_POST(self):
        global seen_created
        length = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(length)
        try:
            with open(secret_path, "r", encoding="utf-8") as f:
                secret = f.read().strip()
        except FileNotFoundError:
            secret = ""

        sig_hdr = self.headers.get("X-Ori-Signature", "")
        delivery_id = self.headers.get("X-Ori-Delivery", "")
        event_hdr = self.headers.get("X-Ori-Event", "")

        if not verify_sig(secret, sig_hdr, body):
            status = 401
            self.send_response(status)
            self.end_headers()
            self.wfile.write(b"invalid signature")
            return

        env = json.loads(body.decode("utf-8"))
        ev = env.get("event", event_hdr)
        with state_lock:
            if ev == "link.created" and not seen_created:
                seen_created = True
                status = 500
            else:
                status = 200
            with open(events_path, "a", encoding="utf-8") as out:
                out.write(json.dumps({
                    "event": ev,
                    "event_id": env.get("id"),
                    "delivery_id": delivery_id,
                    "status": status,
                    "data": env.get("data"),
                }) + "\n")
                out.flush()

        self.send_response(status)
        self.end_headers()
        self.wfile.write(b"simulated error" if status == 500 else b"accepted")

    def log_message(self, format, *args):
        pass


ThreadingHTTPServer(("127.0.0.1", port), Handler).serve_forever()
EOF

cat <<'EOF' >"$TMP/smtp_stub.py"
import json
import socketserver
import sys
import threading

port = int(sys.argv[1])
mails_path = sys.argv[2]
write_lock = threading.Lock()


class SMTPHandler(socketserver.StreamRequestHandler):
    def send_line(self, line):
        self.wfile.write((line + "\r\n").encode("utf-8"))
        self.wfile.flush()

    def handle(self):
        self.send_line("220 smoke-smtp ESMTP ready")
        mail_from = ""
        rcpt_to = []
        while True:
            raw = self.rfile.readline()
            if not raw:
                break
            line = raw.decode("utf-8", errors="replace").rstrip("\r\n")
            upper = line.upper()
            if upper.startswith("EHLO ") or upper.startswith("HELO ") or upper in ("EHLO", "HELO"):
                self.send_line("250 OK")
            elif upper.startswith("MAIL FROM:"):
                mail_from = line[10:].strip()
                rcpt_to = []
                self.send_line("250 OK")
            elif upper.startswith("RCPT TO:"):
                rcpt_to.append(line[8:].strip())
                self.send_line("250 OK")
            elif upper == "DATA":
                self.send_line("354 End data with <CR><LF>.<CR><LF>")
                lines = []
                while True:
                    dline = self.rfile.readline()
                    if not dline:
                        break
                    decoded = dline.decode("utf-8", errors="replace").rstrip("\r\n")
                    if decoded == ".":
                        break
                    if decoded.startswith(".."):
                        decoded = decoded[1:]
                    lines.append(decoded)
                with write_lock:
                    with open(mails_path, "a", encoding="utf-8") as f:
                        f.write(json.dumps({
                            "mail_from": mail_from,
                            "rcpt_to": rcpt_to,
                            "data": "\n".join(lines),
                        }) + "\n")
                        f.flush()
                self.send_line("250 2.0.0 Queued")
            elif upper == "RSET":
                mail_from = ""
                rcpt_to = []
                self.send_line("250 OK")
            elif upper == "NOOP":
                self.send_line("250 OK")
            elif upper == "QUIT":
                self.send_line("221 Bye")
                break
            else:
                self.send_line("500 unrecognized command")


class Server(socketserver.ThreadingMixIn, socketserver.TCPServer):
    allow_reuse_address = True


Server(("127.0.0.1", port), SMTPHandler).serve_forever()
EOF

: >"$TMP/webhook_events.jsonl"
: >"$TMP/smtp_mails.jsonl"
python3 "$TMP/webhook_stub.py" "$webhook_stub_port" "$TMP/webhook_secret.txt" "$TMP/webhook_events.jsonl" >"$TMP/webhook_stub.log" 2>&1 &
WEBHOOK_STUB_PID=$!
python3 "$TMP/smtp_stub.py" "$smtp_stub_port" "$TMP/smtp_mails.jsonl" >"$TMP/smtp_stub.log" 2>&1 &
SMTP_STUB_PID=$!

i=0
while ! curl -fsS --max-time 1 "http://$WEBHOOK_STUB_HOST/health" >/dev/null 2>&1; do
	kill -0 "$WEBHOOK_STUB_PID" 2>/dev/null || fail '本地 Webhook 接收桩启动失败'
	i=$((i + 1))
	[ "$i" -ge 50 ] && fail '本地 Webhook 接收桩 5 秒内未就绪'
	sleep 0.1
done

i=0
while ! python3 -c "import socket; socket.create_connection(('127.0.0.1', int('$smtp_stub_port')), timeout=1).close()" >/dev/null 2>&1; do
	kill -0 "$SMTP_STUB_PID" 2>/dev/null || fail '本地 SMTP 接收桩启动失败'
	i=$((i + 1))
	[ "$i" -ge 50 ] && fail '本地 SMTP 接收桩 5 秒内未就绪'
	sleep 0.1
done

WORKER_ADDR=$worker_addr \
WEBHOOK_SECRET_KEY=$SMOKE_WEBHOOK_KEY \
	"$CONSOLE_BIN" worker --config "$TMP/smoke.yaml" --allow-test-host "$RISK_STUB_HOST" --allow-test-host "$WEBHOOK_STUB_HOST" >"$WORKER_LOG" 2>&1 &
WORKER_PID=$!
wait_ready "$WORKER_BASE" "$WORKER_PID" worker

status=$(request "$WORKER_BASE" GET /readyz)
assert_eq "$status" 200 'worker GET /readyz 状态码'
assert_eq "$(cat "$TMP/body")" 'ok' 'worker GET /readyz 响应体'

phish_url="http://$RISK_STUB_HOST/phish.html"
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-H "Authorization: Bearer $SMOKE_API_KEY" \
	-H "traceparent: $SMOKE_TRACEPARENT" \
	-d "{\"url\":\"$phish_url\"}" "$CONSOLE_BASE/api/v1/links")
assert_eq "$status" 201 '创建待风控短链状态码'
risk_location=$(header Location)
risk_code=${risk_location#/r/}

i=0
while :; do
	status=$(request "$CONSOLE_BASE" GET "/api/v1/links/$risk_code")
	assert_eq "$status" 200 '轮询风控短链详情状态码'
	if grep -q '"status":"banned"' "$TMP/body"; then
		break
	fi
	i=$((i + 1))
	[ "$i" -ge 100 ] && fail "异步风控 10 秒内未自动封禁: $(cat "$TMP/body")"
	sleep 0.1
done
grep -q '"ban_reason":"phishing"' "$TMP/body" || fail "风控自动封禁缺少 ban_reason=phishing: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "traceparent: $SMOKE_TRACEPARENT" "$REDIRECTOR_BASE/r/$risk_code")
assert_eq "$status" 404 '异步风控封禁后跳转应返回 404'

echo 'smoke: realtime sse events (worker -> redis pubsub -> console)'
rm -f "$TMP/sse_ready" "$TMP/sse_events.jsonl"
SSE_STREAM_URL="$CONSOLE_BASE/api/v1/events" \
SSE_BEARER_TOKEN="$SMOKE_API_KEY" \
SSE_READY_FILE="$TMP/sse_ready" \
SSE_OUT_FILE="$TMP/sse_events.jsonl" \
python3 - <<'PY' &
import os, urllib.request

req = urllib.request.Request(
    os.environ["SSE_STREAM_URL"],
    headers={
        "Authorization": "Bearer " + os.environ["SSE_BEARER_TOKEN"],
        "Accept": "text/event-stream",
    },
)
with urllib.request.urlopen(req, timeout=15) as resp:
    if resp.status != 200:
        raise SystemExit(f"unexpected sse status {resp.status}")
    ready_written = False
    event_name = ""
    data_lines = []
    for raw_line in resp:
        line = raw_line.decode("utf-8", "replace").rstrip("\r\n")
        if not ready_written and line.startswith(":"):
            with open(os.environ["SSE_READY_FILE"], "w", encoding="utf-8") as rf:
                rf.write("ready\n")
            ready_written = True
            continue
        if line == "":
            if data_lines:
                payload = "\n".join(data_lines)
                with open(os.environ["SSE_OUT_FILE"], "a", encoding="utf-8") as of:
                    of.write(event_name + "\t" + payload + "\n")
                    of.flush()
            event_name = ""
            data_lines = []
        elif line.startswith("event:"):
            event_name = line[len("event:"):].strip()
        elif line.startswith("data:"):
            data_lines.append(line[len("data:"):].strip())
PY
sse_sub_pid=$!

i=0
while [ ! -f "$TMP/sse_ready" ]; do
	kill -0 "$sse_sub_pid" 2>/dev/null || fail 'SSE 监听脚本提前退出'
	i=$((i + 1))
	[ "$i" -ge 50 ] && { kill "$sse_sub_pid" 2>/dev/null || true; fail 'SSE 连接 5 秒内未完成握手'; }
	sleep 0.1
done

sse_phish_url="https://example.com/smoke-phish-marker-sse-$$"
status=$(request "$CONSOLE_BASE" POST /api/v1/links "{\"url\":\"$sse_phish_url\"}")
assert_eq "$status" 201 '创建触发 SSE 推送的风控短链状态码'
sse_loc=$(header Location)
sse_code=${sse_loc#/r/}

i=0
while [ ! -s "$TMP/sse_events.jsonl" ] || ! grep -Fq "\"code\":\"$sse_code\"" "$TMP/sse_events.jsonl"; do
	i=$((i + 1))
	if [ "$i" -ge 100 ]; then
		kill "$sse_sub_pid" 2>/dev/null || true
		wait "$sse_sub_pid" 2>/dev/null || true
		fail "10 秒内未通过 SSE 收到 worker 封禁事件($sse_code): $(cat "$TMP/sse_events.jsonl" 2>/dev/null)"
	fi
	sleep 0.1
done
kill "$sse_sub_pid" 2>/dev/null || true
wait "$sse_sub_pid" 2>/dev/null || true
grep -Fq "link.risk_scan.banned" "$TMP/sse_events.jsonl" || fail "SSE 事件类型不对: $(cat "$TMP/sse_events.jsonl")"
grep -Fq '"ban_reason":"phishing"' "$TMP/sse_events.jsonl" || fail "SSE 事件载荷缺少 ban_reason=phishing: $(cat "$TMP/sse_events.jsonl")"

echo 'smoke: tracing correlation (logs + jobs.traceparent)'
job_tp=$(psql_cmd "$TEST_DATABASE_URL" -Atc "SELECT traceparent FROM jobs WHERE kind = 'link.risk_scan' AND payload->>'code' = '$risk_code' ORDER BY id DESC LIMIT 1")
case "$job_tp" in
	00-"$SMOKE_TRACE_ID"-*-01) ;;
	*) fail "jobs.traceparent 未持久化入队 trace_id=$SMOKE_TRACE_ID: got '$job_tp'" ;;
esac
python3 -c "
import json, sys

def read_entries(path):
    with open(path, 'r', encoding='utf-8') as f:
        return [json.loads(line) for line in f if line.strip()]

console_ok = any(e.get('trace_id') == '$SMOKE_TRACE_ID' and e.get('span_id') for e in read_entries('$CONSOLE_LOG'))
redir_ok = any(e.get('trace_id') == '$SMOKE_TRACE_ID' and e.get('span_id') for e in read_entries('$REDIRECTOR_LOG'))
worker_ok = any(
    e.get('msg') == 'job' and e.get('job_kind') == 'link.risk_scan'
    and e.get('result') == 'done' and e.get('code') == '$risk_code'
    and e.get('ban_reason') == 'phishing'
    and e.get('source_trace_id') == '$SMOKE_TRACE_ID'
    and len(e.get('trace_id', '')) == 32 and len(e.get('span_id', '')) == 16
    for e in read_entries('$WORKER_LOG')
)
if not (console_ok and redir_ok and worker_ok):
    print(f'console_ok={console_ok} redir_ok={redir_ok} worker_ok={worker_ok}', file=sys.stderr)
    sys.exit(1)
" || fail '日志 Phase C trace_id/span_id 跨进程关联校验失败'

status=$(request "$CONSOLE_BASE" GET '/api/v1/links?status=banned')
assert_eq "$status" 200 'GET /api/v1/links?status=banned 状态码'
grep -Fq "\"code\":\"$risk_code\"" "$TMP/body" || fail "status=banned 列表缺少风控封禁短码 $risk_code: $(cat "$TMP/body")"
if grep -Fq '"status":"active"' "$TMP/body"; then
	fail "status=banned 列表返回了 active 短链: $(cat "$TMP/body")"
fi
status=$(request "$CONSOLE_BASE" GET '/api/v1/links?q=phish.html')
assert_eq "$status" 200 'GET /api/v1/links?q=phish.html 状态码'
grep -Fq "\"code\":\"$risk_code\"" "$TMP/body" || fail "q=phish.html 列表缺少目标短码 $risk_code: $(cat "$TMP/body")"
status=$(request "$CONSOLE_BASE" GET '/api/v1/links?status=invalid')
assert_eq "$status" 400 '非法 status 筛选应返回 400'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$return_cookies" "$CONSOLE_BASE/api/v1/audit-logs?action=link.ban")
assert_eq "$status" 200 '异步风控封禁后 GET /api/v1/audit-logs 状态码'
grep -Fq '"actor_kind":"system"' "$TMP/body" || fail "异步风控审计日志缺少 actor_kind=system: $(cat "$TMP/body")"
grep -Fq "\"target_id\":\"$risk_code\"" "$TMP/body" || fail "异步风控审计日志缺少 target_id=$risk_code: $(cat "$TMP/body")"
grep -Fq '"request_id":"job:' "$TMP/body" || fail "异步风控审计日志缺少 job request_id: $(cat "$TMP/body")"

echo 'smoke: webhooks and async invitation email'
status=$(request "$CONSOLE_BASE" GET /api/v1/webhooks)
assert_eq "$status" 403 'API Key 访问 /api/v1/webhooks 应返回 403'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$return_cookies" \
	-d "{\"url\":\"http://$WEBHOOK_STUB_HOST/hook\",\"description\":\"smoke hook\",\"events\":[\"link.created\",\"link.updated\",\"link.deleted\",\"link.banned\",\"link.unbanned\"]}" \
	"$CONSOLE_BASE/api/v1/webhooks")
assert_eq "$status" 201 'POST /api/v1/webhooks 状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'POST /api/v1/webhooks Cache-Control'
wh_id=$(sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p' "$TMP/body")
wh_secret=$(sed -n 's/.*"secret":"\(whsec_[0-9a-f]\{64\}\)".*/\1/p' "$TMP/body")
[ -n "$wh_id" ] && [ -n "$wh_secret" ] || fail "无法解析 Webhook ID 或 secret: $(cat "$TMP/body")"
printf '%s' "$wh_secret" >"$TMP/webhook_secret.txt"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H "X-Org-ID: $smoke_tenant_id" \
	-b "$return_cookies" \
	"$CONSOLE_BASE/api/v1/webhooks/$wh_id/test")
assert_eq "$status" 202 'POST /api/v1/webhooks/{id}/test 状态码'
ping_delivery_id=$(sed -n 's/.*"delivery_id":"\(dlv_[0-9][0-9]*\)".*/\1/p' "$TMP/body")
[ -n "$ping_delivery_id" ] || fail "无法解析 test ping delivery_id: $(cat "$TMP/body")"

i=0
while ! python3 -c "
import json, sys
with open('$TMP/webhook_events.jsonl', 'r', encoding='utf-8') as f:
    rows = [json.loads(line) for line in f if line.strip()]
sys.exit(0 if any(r['event'] == 'webhook.ping' and r['status'] == 200 and r['delivery_id'] == '$ping_delivery_id' for r in rows) else 1)
" >/dev/null 2>&1; do
	i=$((i + 1))
	[ "$i" -ge 100 ] && fail "webhook.ping 10 秒内未成功送达: $(cat "$TMP/webhook_events.jsonl")"
	sleep 0.1
done

wh_safe_url="http://$RISK_STUB_HOST/safe.html"
status=$(request "$CONSOLE_BASE" POST /api/v1/links "{\"url\":\"$wh_safe_url\"}")
assert_eq "$status" 201 '创建触发 Webhook 的短链状态码'
wh_location=$(header Location)
wh_code=${wh_location#/r/}

i=0
while ! python3 -c "
import json, sys
with open('$TMP/webhook_events.jsonl', 'r', encoding='utf-8') as f:
    rows = [json.loads(line) for line in f if line.strip()]
by_del = {}
for r in rows:
    if r['event'] == 'link.created' and isinstance(r.get('data'), dict) and r['data'].get('code') == '$wh_code':
        by_del.setdefault(r['delivery_id'], []).append(r['status'])
sys.exit(0 if any(500 in statuses and 200 in statuses for statuses in by_del.values()) else 1)
" >/dev/null 2>&1; do
	i=$((i + 1))
	[ "$i" -ge 100 ] && fail "link.created Webhook 500->200 同 DeliveryID 重试 10 秒内未完成: $(cat "$TMP/webhook_events.jsonl")"
	sleep 0.1
done

status=$(request "$CONSOLE_BASE" PATCH "/api/v1/links/$wh_code" "{\"url\":\"$wh_safe_url?v=2\"}")
assert_eq "$status" 200 'Webhook 生命周期 PATCH 短链状态码'
WEBHOOK_SECRET_KEY=$SMOKE_WEBHOOK_KEY ./bin/console link ban --code "$wh_code" --reason spam || fail 'Webhook 生命周期 link ban 失败'
WEBHOOK_SECRET_KEY=$SMOKE_WEBHOOK_KEY ./bin/console link unban --code "$wh_code" || fail 'Webhook 生命周期 link unban 失败'
status=$(request "$CONSOLE_BASE" DELETE "/api/v1/links/$wh_code")
assert_eq "$status" 204 'Webhook 生命周期 DELETE 短链状态码'

i=0
while ! python3 -c "
import json, sys
with open('$TMP/webhook_events.jsonl', 'r', encoding='utf-8') as f:
    rows = [json.loads(line) for line in f if line.strip()]
got = {r['event'] for r in rows if r['status'] == 200 and isinstance(r.get('data'), dict) and r['data'].get('code') == '$wh_code'}
want = {'link.created', 'link.updated', 'link.banned', 'link.unbanned', 'link.deleted'}
sys.exit(0 if want.issubset(got) else 1)
" >/dev/null 2>&1; do
	i=$((i + 1))
	[ "$i" -ge 100 ] && fail "link 完整生命周期 Webhook 事件 10 秒内未全部送达: $(cat "$TMP/webhook_events.jsonl")"
	sleep 0.1
done

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$return_cookies" \
	"$CONSOLE_BASE/api/v1/webhooks/$wh_id/deliveries?limit=20")
assert_eq "$status" 200 'GET /api/v1/webhooks/{id}/deliveries 状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'GET /api/v1/webhooks/{id}/deliveries Cache-Control'
for token in '"status":"retry"' '"status":"success"' '"event":"webhook.ping"' '"event":"link.created"' '"event":"link.deleted"'; do
	grep -Fq "$token" "$TMP/body" || fail "deliveries 缺少预期字段 $token: $(cat "$TMP/body")"
done

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$return_cookies" \
	-d '{"email":"invitee-smoke@example.com","role":"member"}' \
	"$CONSOLE_BASE/api/v1/invitations")
assert_eq "$status" 201 '创建触发异步邮件的邀请状态码'
email_invite_token=$(sed -n 's/.*"invite_token":"\(orii_[0-9a-f]\{64\}\)".*/\1/p' "$TMP/body")
[ -n "$email_invite_token" ] || fail "创建邮箱邀请响应缺少 invite_token: $(cat "$TMP/body")"

i=0
while ! python3 -c "
import json, sys
with open('$TMP/smtp_mails.jsonl', 'r', encoding='utf-8') as f:
    rows = [json.loads(line) for line in f if line.strip()]
ok = any(
    any('invitee-smoke@example.com' in rcpt for rcpt in r.get('rcpt_to', []))
    and 'smoke' in r.get('data', '')
    and '$CONSOLE_BASE/invitations/accept?token=$email_invite_token' in r.get('data', '')
    for r in rows
)
sys.exit(0 if ok else 1)
" >/dev/null 2>&1; do
	i=$((i + 1))
	[ "$i" -ge 100 ] && fail "异步邀请邮件 10 秒内未送达本地 SMTP 桩: $(cat "$TMP/smtp_mails.jsonl")"
	sleep 0.1
done

i=0
while [ "$(psql_cmd "$TEST_DATABASE_URL" -Atqc "SELECT count(*) FROM jobs WHERE kind = 'invitation.email' AND status = 'done'" 2>/dev/null)" != "1" ]; do
	i=$((i + 1))
	[ "$i" -ge 50 ] && fail 'invitation.email 任务 5 秒内未写回 done 终态'
	sleep 0.1
done
token_left=$(psql_cmd "$TEST_DATABASE_URL" -Atqc "SELECT count(*) FROM jobs WHERE kind = 'invitation.email' AND payload ? 'token'")
assert_eq "$token_left" 0 'invitation.email 完成后 jobs.payload 必须已剥离 token'

echo 'smoke: direct invitation link with phone otp'
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$return_cookies" \
	-d '{"role":"member"}' \
	"$CONSOLE_BASE/api/v1/invitations")
assert_eq "$status" 201 '创建无邮箱直兑邀请链接状态码'
link_inv_token=$(sed -n 's/.*"invite_token":"\(orii_[0-9a-f]\{64\}\)".*/\1/p' "$TMP/body")
[ -n "$link_inv_token" ] || fail "无邮箱邀请缺少 invite_token: $(cat "$TMP/body")"
email_job_cnt=$(psql_cmd "$TEST_DATABASE_URL" -Atqc "SELECT count(*) FROM jobs WHERE kind = 'invitation.email'")
assert_eq "$email_job_cnt" 1 '无邮箱邀请不得入队 invitation.email 任务'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"token\":\"$link_inv_token\"}" \
	"$CONSOLE_BASE/api/v1/invitations/preview")
assert_eq "$status" 200 '匿名预览直兑邀请状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'preview Cache-Control'
grep -Fq '"requires_email":false' "$TMP/body" || fail "匿名预览缺少 requires_email=false: $(cat "$TMP/body")"
if grep -Fq '"organization_id"' "$TMP/body"; then
	fail "未接受前预览不应泄露 organization_id: $(cat "$TMP/body")"
fi

smoke_phone2='+8613800138088'
status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"phone\":\"$smoke_phone2\"}" \
	"$CONSOLE_BASE/api/v1/auth/phone/send-code")
assert_eq "$status" 200 '直兑邀请前手机号发送验证码状态码'
smoke_otp_code2=$(python3 -c "
import json, sys
with open('$TMP/sms_messages.jsonl', 'r', encoding='utf-8') as f:
    rows = [json.loads(line) for line in f if line.strip()]
for r in reversed(rows):
    if r.get('to') == '$smoke_phone2':
        print(r.get('code', ''))
        sys.exit(0)
sys.exit(1)
") || fail "本地 SMS 桩未收到 $smoke_phone2 的验证码"
phone2_cookies=$TMP/phone2_cookies.txt
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-c "$phone2_cookies" \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"phone\":\"$smoke_phone2\",\"code\":\"$smoke_otp_code2\"}" \
	"$CONSOLE_BASE/api/v1/auth/phone/verify")
assert_eq "$status" 200 'Phone OTP 用户登录以接受直兑邀请状态码'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-b "$phone2_cookies" \
	-d "{\"token\":\"$link_inv_token\"}" \
	"$CONSOLE_BASE/api/v1/invitations/accept")
assert_eq "$status" 200 'Phone OTP 用户接受直兑邀请状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'accept Cache-Control'
grep -Fq "\"organization_id\":$smoke_tenant_id" "$TMP/body" || fail "accept 缺少预期 organization_id: $(cat "$TMP/body")"
grep -Fq '"already_member":false' "$TMP/body" || fail "accept 缺少 already_member=false: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-b "$phone2_cookies" "$CONSOLE_BASE/api/v1/me")
assert_eq "$status" 200 '直兑加入组织后 GET /api/v1/me 状态码'
grep -Fq "\"id\":$smoke_tenant_id" "$TMP/body" || fail "直兑后 /me 未包含目标组织: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-b "$phone2_cookies" \
	-d "{\"token\":\"$link_inv_token\"}" \
	"$CONSOLE_BASE/api/v1/invitations/accept")
assert_eq "$status" 200 '本人重复接受同一邀请幂等状态码'
grep -Fq '"already_member":true' "$TMP/body" || fail "重复 accept 缺少 already_member=true: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"token\":\"$link_inv_token\"}" \
	"$CONSOLE_BASE/api/v1/invitations/preview")
assert_eq "$status" 404 '已兑现邀请再次匿名预览应返回 404'

echo 'smoke: email otp login (account linking + invitation redeem)'
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"email\":\"$SMOKE_OIDC_USER_EMAIL\"}" \
	"$CONSOLE_BASE/api/v1/auth/email/send-code")
assert_eq "$status" 200 'POST /api/v1/auth/email/send-code 状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'email send-code Cache-Control'
grep -Fq '"cooldown_seconds":60' "$TMP/body" || fail "email send-code 缺少 cooldown_seconds: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"email\":\"$SMOKE_OIDC_USER_EMAIL\"}" \
	"$CONSOLE_BASE/api/v1/auth/email/send-code")
assert_eq "$status" 429 '邮箱验证码冷却期内重复发码应返回 429'
email_retry_after=$(header Retry-After)
case "$email_retry_after" in
	''|*[!0-9]*) fail "Email OTP 冷却 Retry-After 不是整数秒: '$email_retry_after'" ;;
esac
[ "$email_retry_after" -ge 1 ] || fail "Email OTP 冷却 Retry-After 小于 1: $email_retry_after"

extract_smtp_otp() {
	python3 -c "
import json, re, sys
target = sys.argv[1]
with open(sys.argv[2], 'r', encoding='utf-8') as f:
    rows = [json.loads(line) for line in f if line.strip()]
for r in reversed(rows):
    if any(target in rcpt for rcpt in r.get('rcpt_to', [])):
        raw = r.get('data', '')
        body = raw.split('\n\n', 1)[1] if '\n\n' in raw else raw
        m = re.search(r'\b(\d{6})\b', body)
        if m:
            print(m.group(1))
            sys.exit(0)
sys.exit(1)
" "$1" "$TMP/smtp_mails.jsonl"
}

email_otp_code=$(extract_smtp_otp "$SMOKE_OIDC_USER_EMAIL") || fail "本地 SMTP 桩未收到 $SMOKE_OIDC_USER_EMAIL 的登录验证码"
wrong_email_otp='000000'
if [ "$email_otp_code" = "$wrong_email_otp" ]; then
	wrong_email_otp='999999'
fi
status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"email\":\"$SMOKE_OIDC_USER_EMAIL\",\"code\":\"$wrong_email_otp\"}" \
	"$CONSOLE_BASE/api/v1/auth/email/verify")
assert_eq "$status" 401 '错误邮箱验证码核验应返回 401'

email_oidc_cookies=$TMP/email_oidc_cookies.txt
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-c "$email_oidc_cookies" \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"email\":\"$SMOKE_OIDC_USER_EMAIL\",\"code\":\"$email_otp_code\"}" \
	"$CONSOLE_BASE/api/v1/auth/email/verify")
assert_eq "$status" 200 '正确邮箱验证码核验应返回 200'
assert_eq "$(header Cache-Control)" 'no-store' 'email verify Cache-Control'
grep -q 'ori_session' "$email_oidc_cookies" || fail 'Email OTP 登录成功后未写入 ori_session Cookie'

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"email\":\"$SMOKE_OIDC_USER_EMAIL\",\"code\":\"$email_otp_code\"}" \
	"$CONSOLE_BASE/api/v1/auth/email/verify")
assert_eq "$status" 401 '已消费邮箱验证码重放应返回 401'

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-b "$email_oidc_cookies" "$CONSOLE_BASE/api/v1/me")
assert_eq "$status" 200 'Email OTP 合并后 GET /api/v1/me 状态码'
linked_user_id=$(python3 -c "import json; print(json.load(open('$TMP/body'))['user']['id'])")
assert_eq "$linked_user_id" "$oidc_user_id" 'Email OTP 必须合并到同一 OIDC user.id'
grep -Fq "\"id\":$smoke_tenant_id,\"name\":\"smoke\",\"role\":\"owner\"" "$TMP/body" \
	|| fail "Email OTP 合并后缺少原组织权限: $(cat "$TMP/body")"

# 新受邀邮箱使用 Email OTP 登录后自动兑现组织邀请。
smoke_email_invitee='email-otp-invitee@example.com'
status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$return_cookies" \
	-d "{\"email\":\"$smoke_email_invitee\",\"role\":\"member\"}" \
	"$CONSOLE_BASE/api/v1/invitations")
assert_eq "$status" 201 '创建 Email OTP 受邀账号邀请状态码'

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"email\":\"$smoke_email_invitee\"}" \
	"$CONSOLE_BASE/api/v1/auth/email/send-code")
assert_eq "$status" 200 '受邀新邮箱发送验证码状态码'
invitee_otp_code=$(extract_smtp_otp "$smoke_email_invitee") || fail "本地 SMTP 桩未收到 $smoke_email_invitee 的验证码"

email_invitee_cookies=$TMP/email_invitee_cookies.txt
status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-c "$email_invitee_cookies" \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"email\":\"$smoke_email_invitee\",\"code\":\"$invitee_otp_code\"}" \
	"$CONSOLE_BASE/api/v1/auth/email/verify")
assert_eq "$status" 200 '受邀新邮箱验证码登录状态码'

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-b "$email_invitee_cookies" "$CONSOLE_BASE/api/v1/me")
assert_eq "$status" 200 '受邀新邮箱 GET /api/v1/me 状态码'
grep -Fq "\"id\":$smoke_tenant_id,\"name\":\"smoke\",\"role\":\"member\"" "$TMP/body" \
	|| fail "受邀新邮箱 Email OTP 登录后未自动兑现组织成员关系: $(cat "$TMP/body")"

echo 'smoke: account settings'
status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	"$CONSOLE_BASE/api/v1/account/identities")
assert_eq "$status" 401 '未登录 GET /api/v1/account/identities 状态码'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X PATCH -H 'Content-Type: application/json' -b "$return_cookies" \
	-d '{"name":"Alice Smoke"}' \
	"$CONSOLE_BASE/api/v1/account/profile")
assert_eq "$status" 200 'PATCH /api/v1/account/profile 状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'account profile Cache-Control'
grep -Fq '"name":"Alice Smoke"' "$TMP/body" || fail "更新昵称响应缺少新昵称: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-b "$return_cookies" "$CONSOLE_BASE/api/v1/account/identities")
assert_eq "$status" 200 'GET /api/v1/account/identities 状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'account identities Cache-Control'
grep -Fq '"provider":"oidc"' "$TMP/body" || fail "身份列表缺少 oidc: $(cat "$TMP/body")"
grep -Fq '"provider":"email"' "$TMP/body" || fail "身份列表缺少 email: $(cat "$TMP/body")"

smoke_bind_phone='+8613800138077'
status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"phone\":\"$smoke_bind_phone\"}" \
	"$CONSOLE_BASE/api/v1/auth/phone/send-code")
assert_eq "$status" 200 '绑定手机号 send-code 状态码'

bind_phone_otp_code=$(python3 -c "
import json, sys
with open('$TMP/sms_messages.jsonl', 'r', encoding='utf-8') as f:
    rows = [json.loads(line) for line in f if line.strip()]
for r in reversed(rows):
    if r.get('to') == '$smoke_bind_phone':
        print(r.get('code', ''))
        sys.exit(0)
sys.exit(1)
") || fail "本地 SMS 桩未收到 $smoke_bind_phone 的绑定验证码"
[ "${#bind_phone_otp_code}" -eq 6 ] || fail "绑定手机号验证码格式非法: $bind_phone_otp_code"

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-d "{\"phone\":\"$smoke_bind_phone\",\"code\":\"$bind_phone_otp_code\"}" \
	"$CONSOLE_BASE/api/v1/auth/phone/bind")
assert_eq "$status" 401 '未登录 POST /api/v1/auth/phone/bind 状态码'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' -b "$return_cookies" \
	-d "{\"phone\":\"$smoke_bind_phone\",\"code\":\"$bind_phone_otp_code\"}" \
	"$CONSOLE_BASE/api/v1/auth/phone/bind")
assert_eq "$status" 200 'POST /api/v1/auth/phone/bind 状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'phone bind Cache-Control'
grep -Fq '"provider":"phone"' "$TMP/body" || fail "绑定手机响应缺少 phone provider: $(cat "$TMP/body")"
grep -Fq '"label":"+86****8077"' "$TMP/body" || fail "绑定手机响应缺少脱敏手机号: $(cat "$TMP/body")"
grep -Fq '"already_bound":false' "$TMP/body" || fail "首次绑定手机不应标记 already_bound: $(cat "$TMP/body")"

phone_identity_id=$(python3 -c "
import json, sys
print(json.load(sys.stdin)['identity']['id'])
" <"$TMP/body") || fail "提取新绑定 phone identity_id 失败: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X DELETE -b "$return_cookies" \
	"$CONSOLE_BASE/api/v1/account/identities/$phone_identity_id")
assert_eq "$status" 204 'DELETE /api/v1/account/identities/{id} 解绑手机号状态码'

# 单身份账号禁止解绑最后一个登录凭据（409），且尝试绑定已被他人持有的 OIDC 身份重定向 bind_error=conflict。
invitee_identity_id=$(curl -sS --max-time 10 -b "$email_invitee_cookies" \
	"$CONSOLE_BASE/api/v1/account/identities" | python3 -c "
import json, sys
items = json.load(sys.stdin).get('items', [])
assert len(items) == 1, items
print(items[0]['id'])
") || fail '获取受邀用户唯一身份 ID 失败'
status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X DELETE -b "$email_invitee_cookies" \
	"$CONSOLE_BASE/api/v1/account/identities/$invitee_identity_id")
assert_eq "$status" 409 '禁止解绑最后一个登录身份应返回 409'
grep -Fq 'at least one login method' "$TMP/body" || fail "409 错误信息不符合预期: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -c "$email_invitee_cookies" -b "$email_invitee_cookies" -w '%{http_code}' \
	-X POST "$CONSOLE_BASE/api/v1/auth/oidc/link")
assert_eq "$status" 200 'POST /api/v1/auth/oidc/link 状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'oidc link Cache-Control'
link_authorize_url=$(python3 -c "import json, sys; print(json.load(sys.stdin)['authorize_url'])" <"$TMP/body") \
	|| fail "oidc link 缺少 authorize_url: $(cat "$TMP/body")"
link_dex_meta=$(curl -sS --max-time 10 -L \
	-o "$TMP/dex_link.html" -w '%{http_code} %{url_effective}' \
	"$link_authorize_url") || fail '访问 OIDC link authorize_url 失败'
assert_eq "${link_dex_meta%% *}" 200 'OIDC link 跳转 Dex 登录页状态码'
link_dex_url=${link_dex_meta#* }
link_end_meta=$(curl -sS --max-time 10 -L \
	-c "$email_invitee_cookies" -b "$email_invitee_cookies" \
	-o "$TMP/body" -w '%{http_code} %{url_effective}' \
	--data-urlencode "login=$SMOKE_OIDC_USER_EMAIL" \
	--data-urlencode "password=$SMOKE_OIDC_USER_PASSWORD" \
	"$link_dex_url") || fail '提交 OIDC link Dex 表单失败'
assert_eq "${link_end_meta%% *}" 200 'OIDC link 冲突重定向后 SPA 落地状态码'
link_end_url=${link_end_meta#* }
case "$link_end_url" in
	"$CONSOLE_BASE/settings/account?"*bind_error=conflict*) ;;
	*) fail "OIDC link 跨账号冲突未附带 bind_error=conflict 跳回 /settings/account: $link_end_url" ;;
esac
case "$link_end_url" in
	*bind_status=error*provider=oidc*|*provider=oidc*bind_status=error*) ;;
	*) fail "OIDC link 冲突重定向缺少 bind_status=error 或 provider=oidc: $link_end_url" ;;
esac

# 多设备会话与下线：再以 Android Mobile UA 登录一条 Alice 会话后逐一与批量踢出。
alice_mobile_cookies=$TMP/alice_mobile_cookies.txt
smoke_mobile_ua='Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36'
mobile_meta=$(curl -sS --max-time 10 -L \
	-A "$smoke_mobile_ua" \
	-c "$alice_mobile_cookies" -b "$alice_mobile_cookies" \
	-o "$TMP/dex_mobile.html" -w '%{http_code} %{url_effective}' \
	"$CONSOLE_BASE/api/v1/auth/oidc/login") || fail '移动设备 UA OIDC 登录初始化失败'
assert_eq "${mobile_meta%% *}" 200 '移动设备 OIDC 跳转 Dex 状态码'
mobile_dex_url=${mobile_meta#* }
status=$(curl -sS --max-time 10 -L \
	-A "$smoke_mobile_ua" \
	-c "$alice_mobile_cookies" -b "$alice_mobile_cookies" \
	-o "$TMP/body" -w '%{http_code}' \
	--data-urlencode "login=$SMOKE_OIDC_USER_EMAIL" \
	--data-urlencode "password=$SMOKE_OIDC_USER_PASSWORD" \
	"$mobile_dex_url") || fail '移动设备 OIDC 表单登录失败'
assert_eq "$status" 200 '移动设备 OIDC callback 状态码'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-b "$return_cookies" "$CONSOLE_BASE/api/v1/account/sessions")
assert_eq "$status" 200 'GET /api/v1/account/sessions 状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'account sessions Cache-Control'
grep -Fq '"device":"mobile"' "$TMP/body" || fail "活跃会话列表未解析出移动设备摘要: $(cat "$TMP/body")"
grep -Fq '"os":"android"' "$TMP/body" || fail "活跃会话列表未解析出 android 系统: $(cat "$TMP/body")"

session_ids=$(python3 -c "
import json, sys
items = json.load(sys.stdin).get('items', [])
assert len(items) >= 3, f'expected >= 3 sessions, got {len(items)}: {items}'
curr = [s['id'] for s in items if s.get('current')]
assert len(curr) == 1, items
mob = [s['id'] for s in items if (not s.get('current')) and s.get('device') == 'mobile']
assert len(mob) >= 1, items
print(f'{curr[0]} {mob[0]}')
" <"$TMP/body") || fail "解析当前与移动端会话 ID 失败: $(cat "$TMP/body")"
current_session_id=${session_ids%% *}
mobile_session_id=${session_ids#* }

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X DELETE -b "$return_cookies" \
	"$CONSOLE_BASE/api/v1/account/sessions/$current_session_id")
assert_eq "$status" 400 '禁止在设备列表踢出当前会话应返回 400'
grep -Fq 'cannot revoke current session' "$TMP/body" || fail "踢出当前会话错误信息不符合预期: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-X DELETE -b "$return_cookies" \
	"$CONSOLE_BASE/api/v1/account/sessions/$mobile_session_id")
assert_eq "$status" 204 'DELETE /api/v1/account/sessions/{id} 踢出移动设备状态码'

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-b "$alice_mobile_cookies" "$CONSOLE_BASE/api/v1/me")
assert_eq "$status" 401 '被踢移动设备重放旧会话应返回 401'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X DELETE -b "$return_cookies" \
	"$CONSOLE_BASE/api/v1/account/sessions")
assert_eq "$status" 200 'DELETE /api/v1/account/sessions 踢出其余设备状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'revoke others Cache-Control'
grep -Fq '"revoked_count":1' "$TMP/body" || fail "踢出其余设备 revoked_count 不为 1: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-b "$email_oidc_cookies" "$CONSOLE_BASE/api/v1/me")
assert_eq "$status" 401 '其余设备在全部下线后应返回 401'

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' \
	-b "$return_cookies" "$CONSOLE_BASE/api/v1/me")
assert_eq "$status" 200 '踢出其余设备后当前会话仍应保持 200'
grep -Fq '"name":"Alice Smoke"' "$TMP/body" || fail "/me 未反映更新后的用户昵称: $(cat "$TMP/body")"

echo 'smoke: C3 bulk actions, streaming CSV exports, and async bulk CSV import'
status=$(request "$CONSOLE_BASE" POST /api/v1/links '{"url":"https://example.com/c3-smoke-1","title":"=cmd|calc"}')
assert_eq "$status" 201 'C3 创建带公式标题测试短链 1'
c3_loc1=$(header Location)
c3_code1=${c3_loc1#/r/}

status=$(request "$CONSOLE_BASE" POST /api/v1/links '{"url":"https://example.com/c3-smoke-2","title":"C3 Normal"}')
assert_eq "$status" 201 'C3 创建测试短链 2'
c3_loc2=$(header Location)
c3_code2=${c3_loc2#/r/}

status=$(request "$CONSOLE_BASE" POST /api/v1/links/bulk "{\"action\":\"disable\",\"codes\":[\"$c3_code1\",\"NOPE0001\",\"$c3_code2\"]}")
assert_eq "$status" 200 'POST /api/v1/links/bulk 部分成功停用状态码'
grep -Fq '"succeeded_count":2' "$TMP/body" || fail "bulk disable succeeded_count 不为 2: $(cat "$TMP/body")"
grep -Fq '"failed_count":1' "$TMP/body" || fail "bulk disable failed_count 不为 1: $(cat "$TMP/body")"
grep -Fq '"error_code":"LINK_NOT_FOUND"' "$TMP/body" || fail "bulk disable 缺少 LINK_NOT_FOUND: $(cat "$TMP/body")"

status=$(request "$REDIRECTOR_BASE" GET "/r/$c3_code1")
assert_eq "$status" 404 '批量停用后短链跳转应返回 404'

status=$(request "$CONSOLE_BASE" POST /api/v1/links/bulk "{\"action\":\"enable\",\"codes\":[\"$c3_code1\",\"$c3_code2\"]}")
assert_eq "$status" 200 'POST /api/v1/links/bulk 批量启用状态码'
grep -Fq '"succeeded_count":2' "$TMP/body" || fail "bulk enable succeeded_count 不为 2: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/c3_links.csv" -D "$TMP/headers" -w '%{http_code}' \
	-H "Authorization: Bearer $SMOKE_API_KEY" \
	"$CONSOLE_BASE/api/v1/links/export")
assert_eq "$status" 200 'GET /api/v1/links/export 状态码'
case "$(header Content-Type)" in
	*text/csv*) ;;
	*) fail "links export Content-Type 异常: $(header Content-Type)" ;;
esac
grep -Fq 'code,domain_host,url,title,status' "$TMP/c3_links.csv" || fail "links export 缺少 CSV 表头: $(head -n 3 "$TMP/c3_links.csv")"
grep -Fq "$c3_code1" "$TMP/c3_links.csv" || fail "links export 缺少短链 $c3_code1"
grep -Fq "'=cmd|calc" "$TMP/c3_links.csv" || fail "links export 未对公式前缀转义"

printf 'url,title,tags\nhttps://example.com/c3-imp-1?x=1,ImportedOne,\nhttps://example.com/c3-imp-2,ImportedTwo,\nftp://bad.example.com,BadRow,\n' >"$TMP/c3_import.csv"
c3_idem_key="smoke-c3-import-$$"
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST \
	-H "Authorization: Bearer $SMOKE_API_KEY" \
	-H 'Content-Type: text/csv; charset=utf-8' \
	-H "Idempotency-Key: $c3_idem_key" \
	--data-binary @"$TMP/c3_import.csv" \
	"$CONSOLE_BASE/api/v1/link-imports?filename=smoke-import.csv")
assert_eq "$status" 202 'POST /api/v1/link-imports 状态码'
c3_import_id=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])' <"$TMP/body")
[ -n "$c3_import_id" ] || fail "解析导入任务 ID 失败: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST \
	-H "Authorization: Bearer $SMOKE_API_KEY" \
	-H 'Content-Type: text/csv; charset=utf-8' \
	-H "Idempotency-Key: $c3_idem_key" \
	--data-binary @"$TMP/c3_import.csv" \
	"$CONSOLE_BASE/api/v1/link-imports?filename=smoke-import.csv")
assert_eq "$status" 202 'POST /api/v1/link-imports 幂等重放状态码'
assert_eq "$(header Idempotency-Replayed)" 'true' 'link-imports Idempotency-Replayed 响应头'
c3_replay_id=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])' <"$TMP/body")
assert_eq "$c3_replay_id" "$c3_import_id" 'link-imports 幂等重放返回的任务 ID'

c3_poll_i=0
c3_import_status=pending
while [ "$c3_poll_i" -lt 60 ]; do
	status=$(request "$CONSOLE_BASE" GET "/api/v1/link-imports/$c3_import_id")
	assert_eq "$status" 200 '轮询 GET /api/v1/link-imports/{id} 状态码'
	c3_import_status=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["status"])' <"$TMP/body")
	if [ "$c3_import_status" = 'completed' ]; then
		break
	fi
	if [ "$c3_import_status" = 'failed' ]; then
		fail "异步批量导入意外失败: $(cat "$TMP/body")"
	fi
	c3_poll_i=$((c3_poll_i + 1))
	sleep 0.1
done
assert_eq "$c3_import_status" 'completed' '异步批量导入在 6 秒内完成'
grep -Fq '"succeeded_rows":2' "$TMP/body" || fail "导入 succeeded_rows 不为 2: $(cat "$TMP/body")"
grep -Fq '"failed_rows":1' "$TMP/body" || fail "导入 failed_rows 不为 1: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" GET "/api/v1/link-imports/$c3_import_id/errors")
assert_eq "$status" 200 'GET /api/v1/link-imports/{id}/errors 状态码'
grep -Fq '"row_number":3' "$TMP/body" || fail "导入失败明细缺少 row_number 3: $(cat "$TMP/body")"
grep -Fq '"error_code":"INVALID_URL"' "$TMP/body" || fail "导入失败明细缺少 INVALID_URL: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/c3_import_errors.csv" -D "$TMP/headers" -w '%{http_code}' \
	-H "Authorization: Bearer $SMOKE_API_KEY" \
	"$CONSOLE_BASE/api/v1/link-imports/$c3_import_id/errors.csv")
assert_eq "$status" 200 'GET /api/v1/link-imports/{id}/errors.csv 状态码'
grep -Fq 'row_number,url,title,expires_at,tags,error_code,error_message' "$TMP/c3_import_errors.csv" || fail "errors.csv 缺少表头"
grep -Fq 'ftp://bad.example.com' "$TMP/c3_import_errors.csv" || fail "errors.csv 缺少坏行记录"

status=$(request "$CONSOLE_BASE" GET /api/v1/audit-logs/export)
assert_eq "$status" 403 'API Key 访问 /api/v1/audit-logs/export 应返回 403'

status=$(curl -sS --max-time 10 -o "$TMP/c3_audit.csv" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$return_cookies" "$CONSOLE_BASE/api/v1/audit-logs/export?action=link.bulk_import")
assert_eq "$status" 200 'GET /api/v1/audit-logs/export 状态码'
assert_eq "$(header Cache-Control)" 'no-store' 'audit-logs export Cache-Control'
grep -Fq 'id,created_at,actor_kind' "$TMP/c3_audit.csv" || fail "audit-logs export 缺少表头"
grep -Fq 'link.bulk_import' "$TMP/c3_audit.csv" || fail "audit-logs export 缺少 link.bulk_import 审计记录"

echo 'smoke: custom slugs and domains'
smoke_slug="smoke-slug-1"
status=$(request "$CONSOLE_BASE" POST /api/v1/links "{\"url\":\"https://example.com/smoke-slug\",\"code\":\"$smoke_slug\"}")
assert_eq "$status" 201 '自定义短码创建短链状态码'
assert_eq "$(header Location)" "/r/$smoke_slug" '自定义短码 Location 响应头'
grep -Fq "\"code\":\"$smoke_slug\"" "$TMP/body" || fail "自定义短码响应缺少 code: $(cat "$TMP/body")"
grep -Fq "\"short_path\":\"/r/$smoke_slug\"" "$TMP/body" || fail "自定义短码响应缺少 short_path: $(cat "$TMP/body")"

status=$(request "$CONSOLE_BASE" POST /api/v1/links "{\"url\":\"https://example.com/smoke-slug-dup\",\"code\":\"$smoke_slug\"}")
assert_eq "$status" 409 '重复自定义短码冲突状态码'
grep -Fq '"code":"LINK_CODE_CONFLICT"' "$TMP/body" || fail "重复自定义短码缺少 LINK_CODE_CONFLICT: $(cat "$TMP/body")"

status=$(request "$REDIRECTOR_BASE" GET "/r/$smoke_slug")
assert_eq "$status" 302 '自定义短码跳转状态码'
assert_eq "$(header Location)" 'https://example.com/smoke-slug' '自定义短码跳转目标 Location'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$return_cookies" \
	-d '{"host":"go.smoke-example.test"}' \
	"$CONSOLE_BASE/api/v1/domains")
assert_eq "$status" 201 '创建自定义域名状态码'
grep -Fq '"status":"pending"' "$TMP/body" || fail "创建自定义域名状态不为 pending: $(cat "$TMP/body")"
grep -Fq '"txt_record_host":"_ori-verify.go.smoke-example.test"' "$TMP/body" || fail "创建自定义域名缺少 txt_record_host: $(cat "$TMP/body")"
smoke_domain_id=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])' <"$TMP/body")
[ -n "$smoke_domain_id" ] || fail "解析自定义域名 ID 失败: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-H "X-Org-ID: $smoke_tenant_id" \
	-b "$return_cookies" \
	"$CONSOLE_BASE/api/v1/domains")
assert_eq "$status" 200 '列举自定义域名状态码'
grep -Fq '"host":"go.smoke-example.test"' "$TMP/body" || fail "自定义域名列表缺少新建域名: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H "X-Org-ID: $smoke_tenant_id" \
	-b "$return_cookies" \
	"$CONSOLE_BASE/api/v1/domains/$smoke_domain_id/verify")
assert_eq "$status" 202 '触发自定义域名 DNS TXT 验证状态码'

status=$(request "$REDIRECTOR_OPS_BASE" GET '/internal/tls-ask?domain=go.smoke-example.test')
assert_eq "$status" 403 '未验证自定义域名访问 /internal/tls-ask 应返回 403'

status=$(request "$REDIRECTOR_OPS_BASE" GET '/internal/tls-ask?domain=invalid_host')
assert_eq "$status" 400 '非法主机名访问 /internal/tls-ask 应返回 400'

status=$(request "$REDIRECTOR_BASE" GET '/internal/tls-ask?domain=go.smoke-example.test')
assert_eq "$status" 404 '业务端口访问 /internal/tls-ask 必须返回 404'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X DELETE -H "X-Org-ID: $smoke_tenant_id" \
	-b "$return_cookies" \
	"$CONSOLE_BASE/api/v1/domains/$smoke_domain_id")
assert_eq "$status" 204 '删除自定义域名状态码'

echo 'smoke: remote mcp (streamable http)'
status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X GET -H "Authorization: Bearer $SMOKE_API_KEY" \
	"$CONSOLE_BASE/api/v1/mcp")
assert_eq "$status" 405 '启用 WEB_DIST_DIR 时 GET /api/v1/mcp 应返回 405'
assert_eq "$(header Allow)" 'POST' 'GET /api/v1/mcp 应返回 Allow: POST'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X DELETE -H "Authorization: Bearer $SMOKE_API_KEY" \
	"$CONSOLE_BASE/api/v1/mcp")
assert_eq "$status" 405 '启用 WEB_DIST_DIR 时 DELETE /api/v1/mcp 应返回 405'
assert_eq "$(header Allow)" 'POST' 'DELETE /api/v1/mcp 应返回 Allow: POST'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H 'Content-Type: application/json' \
	-H 'Accept: application/json, text/event-stream' \
	-d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}' \
	"$CONSOLE_BASE/api/v1/mcp")
assert_eq "$status" 401 '未认证访问远程 MCP 应返回 401'

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H "Authorization: Bearer $SMOKE_API_KEY" \
	-H 'Content-Type: application/json' \
	-H 'Accept: application/json, text/event-stream' \
	-d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}' \
	"$CONSOLE_BASE/api/v1/mcp")
assert_eq "$status" 200 'API Key 访问远程 MCP tools/list 状态码'
grep -Fq '"create_link"' "$TMP/body" || fail "远程 MCP tools/list 缺少 create_link: $(cat "$TMP/body")"
grep -Fq '"get_org_overview"' "$TMP/body" || fail "远程 MCP tools/list 缺少 get_org_overview: $(cat "$TMP/body")"

status=$(curl -sS --max-time 10 -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' \
	-X POST -H "Authorization: Bearer $SMOKE_API_KEY" \
	-H 'Content-Type: application/json' \
	-H 'Accept: application/json, text/event-stream' \
	-d '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_links","arguments":{"limit":5}}}' \
	"$CONSOLE_BASE/api/v1/mcp")
assert_eq "$status" 200 'API Key 调用远程 MCP list_links 状态码'
grep -Fq '\"items\"' "$TMP/body" || fail "远程 MCP list_links 响应缺少 items: $(cat "$TMP/body")"
grep -Fq 'smoke-slug-1' "$TMP/body" || fail "远程 MCP list_links 未返回刚创建的短链: $(cat "$TMP/body")"

echo 'smoke: metrics'
status=$(request "$REDIRECTOR_OPS_BASE" GET /metrics)
assert_eq "$status" 200 'redirector GET /metrics 状态码'
grep -q 'ori_build_info{' "$TMP/body" || fail 'redirector 指标里没有 ori_build_info'
grep -q 'ori_http_requests_total' "$TMP/body" || fail 'redirector 指标里没有 ori_http_requests_total'
grep -q 'ori_cache_gets_total{result="hit"}' "$TMP/body" || fail 'redirector 没有缓存命中，创建可能没有写穿'
# 正常短码的首次 GET 必须命中 console 写穿的正缓存，不能留下成功的数据库查询。
# 否则 ori_cache_gets_total{hit} 可能只是 redirector 自己回源后写缓存造成的。
if grep -q 'ori_store_operations_total{operation="get",result="success"}' "$TMP/body"; then
	fail 'redirector 首次跳转回源了数据库，console 可能没有写穿缓存'
fi
grep -q 'ori_clicks_' "$TMP/body" || fail 'redirector 指标里没有点击指标'

status=$(request "$CONSOLE_OPS_BASE" GET /metrics)
assert_eq "$status" 200 'console GET /metrics 状态码'
grep -q 'ori_build_info{' "$TMP/body" || fail 'console 指标里没有 ori_build_info'
grep -q 'ori_http_requests_total' "$TMP/body" || fail 'console 指标里没有 ori_http_requests_total'
grep -q 'ori_cache_writes_total{result="success"}' "$TMP/body" || fail 'console 没有成功写缓存，创建可能没有写穿'
grep -q 'ori_store_operations_total{operation="create",result="success"}' "$TMP/body" || fail 'console 指标里没有创建存储操作'
grep -q 'ori_sse_connections_total' "$TMP/body" || fail 'console 指标缺少 ori_sse_connections_total'
grep -q 'ori_sse_events_delivered_total{event_type="link.risk_scan.banned"}' "$TMP/body" || fail 'console 指标缺少 SSE 封禁事件投递计数'
if grep -q 'ori_clicks_' "$TMP/body"; then
	fail 'console 不应启动 ClickRecorder'
fi

status=$(request "$WORKER_BASE" GET /metrics)
assert_eq "$status" 200 'worker GET /metrics 状态码'
grep -q 'ori_build_info{' "$TMP/body" || fail 'worker 指标里没有 ori_build_info'
grep -q 'ori_jobs_processed_total{kind="link.risk_scan",result="done"}' "$TMP/body" || fail 'worker 指标缺少已完成风控任务计数'
grep -q 'ori_jobs_processed_total{kind="webhook.deliver",result="done"}' "$TMP/body" || fail 'worker 指标缺少已完成 Webhook 投递任务计数'
grep -q 'ori_jobs_processed_total{kind="invitation.email",result="done"}' "$TMP/body" || fail 'worker 指标缺少已完成邀请邮件任务计数'
grep -q 'ori_webhook_deliveries_total{event="link.created",result="retry"}' "$TMP/body" || fail 'worker 指标缺少 Webhook 重试计数'
grep -q 'ori_webhook_deliveries_total{event="link.created",result="success"}' "$TMP/body" || fail 'worker 指标缺少 Webhook 成功计数'
grep -q 'ori_jobs_oldest_pending_age_seconds{kind="link.risk_scan"}' "$TMP/body" || fail 'worker 指标缺少最老待执行任务时长'
grep -q 'ori_events_published_total{event_type="link.risk_scan.banned",result="ok"}' "$TMP/body" || fail 'worker 指标缺少风控封禁 SSE 事件发布计数'
grep -q 'ori_bulk_import_jobs_total{status="completed"}' "$TMP/body" || fail 'worker 指标缺少批量导入完成任务计数'
grep -q 'ori_bulk_import_rows_total{outcome="succeeded"}' "$TMP/body" || fail 'worker 指标缺少批量导入成功行数计数'

echo 'smoke: shutdown'
# 看门狗：服务卡在关停流程里时最多等 20 秒，避免冒烟把 CI 拖到 job 超时。
( sleep 20; kill -KILL "$REDIRECTOR_PID" "$CONSOLE_PID" "$WORKER_PID" 2>/dev/null ) &
WATCHDOG_PID=$!
# 进程可能在上一次请求后已经退出；这里失败不能触发 set -e，交给后面的 wait 报状态。
kill -TERM "$REDIRECTOR_PID" "$CONSOLE_PID" "$WORKER_PID" 2>/dev/null || true
redirector_status=0
console_status=0
worker_status=0
wait "$REDIRECTOR_PID" || redirector_status=$?
wait "$CONSOLE_PID" || console_status=$?
wait "$WORKER_PID" || worker_status=$?
kill "$WATCHDOG_PID" 2>/dev/null || true
wait "$WATCHDOG_PID" 2>/dev/null || true
WATCHDOG_PID=
REDIRECTOR_PID=
CONSOLE_PID=
WORKER_PID=
assert_eq "$redirector_status" 0 'redirector SIGTERM 后的退出码'
assert_eq "$console_status" 0 'console SIGTERM 后的退出码'
assert_eq "$worker_status" 0 'worker SIGTERM 后的退出码'

python3 -c "
import json, sys
with open('$TMP/otlp_requests.jsonl', 'r', encoding='utf-8') as f:
    rows = [json.loads(line) for line in f if line.strip()]
seen = set()
for r in rows:
    if r.get('path') == '/v1/traces' and r.get('bytes', 0) > 0:
        seen.update(r.get('services', []))
want = {'redirector', 'console', 'console-worker'}
if not want.issubset(seen):
    print(f'seen={seen}, want={want}', file=sys.stderr)
    sys.exit(1)
" || fail "停机后 OTLP 接收桩未收到全部三个服务的 traces: $(cat "$TMP/otlp_requests.jsonl")"

echo 'smoke: minimal single-pg mode (no redis, no analytics, no risk scan)'
psql_cmd "$TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -q -c "DELETE FROM jobs" \
	|| fail '清理极简模式前置 jobs 失败'

ORI_CONFIG='' \
OTEL_EXPORTER_OTLP_ENDPOINT='' \
REDIS_URL='' \
VISITOR_SALT='' \
FEATURE_ANALYTICS=false \
FEATURE_RISK_SCAN=false \
ADDR=$redirector_addr \
OPS_ADDR=$redirector_ops_addr \
	./bin/redirector >"$REDIRECTOR_LOG" 2>&1 &
REDIRECTOR_PID=$!

ORI_CONFIG='' \
OTEL_EXPORTER_OTLP_ENDPOINT='' \
REDIS_URL='' \
FEATURE_ANALYTICS=false \
FEATURE_RISK_SCAN=false \
OIDC_CLIENT_SECRET='' \
GITHUB_CLIENT_SECRET='' \
SMS_WEBHOOK_TOKEN='' \
WEBHOOK_SECRET_KEY='' \
SMTP_PASSWORD='' \
RISK_GSB_API_KEY='' \
RISK_LLM_API_KEY='' \
CONSOLE_ADDR=$console_addr \
CONSOLE_OPS_ADDR=$console_ops_addr \
	"$CONSOLE_BIN" serve >"$CONSOLE_LOG" 2>&1 &
CONSOLE_PID=$!

wait_ready "$REDIRECTOR_OPS_BASE" "$REDIRECTOR_PID" redirector-minimal
wait_ready "$CONSOLE_OPS_BASE" "$CONSOLE_PID" console-minimal

status=$(curl -sS --max-time 10 -o "$TMP/body" -w '%{http_code}' "$CONSOLE_BASE/api/v1/capabilities")
assert_eq "$status" 200 '极简模式 GET /api/v1/capabilities 状态码'
grep -Fq '"auth_methods":[]' "$TMP/body" || fail "极简模式 auth_methods 应为空: $(cat "$TMP/body")"
grep -Fq '"analytics":false' "$TMP/body" || fail "极简模式 analytics 应为 false: $(cat "$TMP/body")"
grep -Fq '"webhooks":false' "$TMP/body" || fail "极简模式 webhooks 应为 false: $(cat "$TMP/body")"
grep -Fq '"risk_scan":false' "$TMP/body" || fail "极简模式 risk_scan 应为 false: $(cat "$TMP/body")"
grep -Fq '"email":false' "$TMP/body" || fail "极简模式 email 应为 false: $(cat "$TMP/body")"
grep -Fq '"events":false' "$TMP/body" || fail "极简模式 events 应为 false: $(cat "$TMP/body")"

minimal_url="https://example.com/smoke-minimal-$$"
status=$(request "$CONSOLE_BASE" POST /api/v1/links "{\"url\":\"$minimal_url\"}")
assert_eq "$status" 201 '极简模式创建短链状态码'
if grep -q '"clicks"' "$TMP/body"; then
	fail "极简模式创建响应不应包含 clicks 字段: $(cat "$TMP/body")"
fi
minimal_loc=$(header Location)
minimal_code=${minimal_loc#/r/}

status=$(request "$REDIRECTOR_BASE" GET "/r/$minimal_code")
assert_eq "$status" 302 '极简模式直连 PG 跳转状态码'
assert_eq "$(header Location)" "$minimal_url" '极简模式跳转 Location'

status=$(request "$CONSOLE_BASE" GET "/api/v1/links/$minimal_code")
assert_eq "$status" 200 '极简模式查询详情状态码'
if grep -q '"clicks"' "$TMP/body"; then
	fail "极简模式详情响应不应包含 clicks 字段: $(cat "$TMP/body")"
fi

status=$(request "$CONSOLE_BASE" GET '/api/v1/links?sort=clicks')
assert_eq "$status" 400 '极简模式 sort=clicks 应返回 400'
status=$(request "$CONSOLE_BASE" GET '/api/v1/links?sort=clicks_today')
assert_eq "$status" 400 '极简模式 sort=clicks_today 应返回 400'
status=$(request "$CONSOLE_BASE" GET "/api/v1/links/$minimal_code/stats")
assert_eq "$status" 404 '极简模式 GET /stats 应返回 404'
status=$(request "$CONSOLE_BASE" GET /api/v1/analytics/overview)
assert_eq "$status" 404 '极简模式 GET /analytics/overview 应返回 404'
status=$(request "$CONSOLE_BASE" GET /api/v1/events)
assert_eq "$status" 404 '极简模式 GET /api/v1/events 应返回 404'

status=$(request "$CONSOLE_BASE" DELETE "/api/v1/links/$minimal_code")
assert_eq "$status" 204 '极简模式删除短链状态码'
status=$(request "$REDIRECTOR_BASE" GET "/r/$minimal_code")
assert_eq "$status" 404 '极简模式删除后跳转应立即 404'

minimal_jobs=$(psql_cmd "$TEST_DATABASE_URL" -Atc "SELECT count(*) FROM jobs")
assert_eq "$minimal_jobs" 0 '极简模式写库不应产生任何外围异步任务'

( sleep 15; kill -KILL "$REDIRECTOR_PID" "$CONSOLE_PID" 2>/dev/null ) &
WATCHDOG_PID=$!
kill -TERM "$REDIRECTOR_PID" "$CONSOLE_PID" 2>/dev/null || true
redirector_status=0
console_status=0
wait "$REDIRECTOR_PID" || redirector_status=$?
wait "$CONSOLE_PID" || console_status=$?
kill "$WATCHDOG_PID" 2>/dev/null || true
wait "$WATCHDOG_PID" 2>/dev/null || true
WATCHDOG_PID=
REDIRECTOR_PID=
CONSOLE_PID=
assert_eq "$redirector_status" 0 '极简模式 redirector SIGTERM 后的退出码'
assert_eq "$console_status" 0 '极简模式 console SIGTERM 后的退出码'

echo 'smoke: ok'
