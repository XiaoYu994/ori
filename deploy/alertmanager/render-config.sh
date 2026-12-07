#!/bin/sh
# Render Alertmanager configuration from environment variables without storing secrets in Git.
# Supports --render-only <out_path> [--password-file <path>] for static validation in CI.
set -eu

RENDER_ONLY=0
OUT_FILE="/tmp/alertmanager.yml"
PASS_FILE="/tmp/alertmanager-smtp.pass"

while [ "$#" -gt 0 ]; do
	case "$1" in
	--render-only)
		[ "$#" -ge 2 ] || {
			echo "render-config.sh: --render-only requires an output path" >&2
			exit 1
		}
		RENDER_ONLY=1
		OUT_FILE="$2"
		shift 2
		;;
	--password-file)
		[ "$#" -ge 2 ] || {
			echo "render-config.sh: --password-file requires a path" >&2
			exit 1
		}
		PASS_FILE="$2"
		shift 2
		;;
	--)
		shift
		break
		;;
	*)
		break
		;;
	esac
done

yaml_quote() {
	val="$1"
	nl=$(printf '\n_')
	nl="${nl%_}"
	cr=$(printf '\r')
	case "$val" in
	*"$nl"* | *"$cr"*)
		echo "render-config.sh: environment variable must not contain newline characters" >&2
		exit 1
		;;
	esac
	escaped=$(printf '%s' "$val" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g')
	printf '"%s"' "$escaped"
}

FEISHU_RELAY_URL="${ALERTMANAGER_FEISHU_URL:-http://alertmanager-feishu:8080/webhook}"
SMTP_SMARTHOST="${ALERT_SMTP_SMARTHOST:-}"
SMTP_FROM="${ALERT_SMTP_FROM:-}"
SMTP_TO="${ALERT_SMTP_TO:-}"
SMTP_USERNAME="${ALERT_SMTP_USERNAME:-}"
SMTP_PASSWORD="${ALERT_SMTP_PASSWORD:-}"
SMTP_REQUIRE_TLS="${ALERT_SMTP_REQUIRE_TLS:-true}"

case "$SMTP_REQUIRE_TLS" in
true | false) ;;
*)
	echo "render-config.sh: ALERT_SMTP_REQUIRE_TLS must be 'true' or 'false', got '$SMTP_REQUIRE_TLS'" >&2
	exit 1
	;;
esac

SMTP_ENABLED=0
if [ -n "$SMTP_SMARTHOST" ] && [ -n "$SMTP_FROM" ] && [ -n "$SMTP_TO" ]; then
	SMTP_ENABLED=1
elif [ -n "$SMTP_SMARTHOST$SMTP_FROM$SMTP_TO$SMTP_USERNAME$SMTP_PASSWORD" ]; then
	echo "render-config.sh: WARN incomplete SMTP config (need ALERT_SMTP_SMARTHOST, ALERT_SMTP_FROM, ALERT_SMTP_TO); critical alerts will use Feishu only" >&2
else
	echo "render-config.sh: INFO SMTP not configured; critical alerts will use Feishu only" >&2
fi

Q_FEISHU_URL=$(yaml_quote "$FEISHU_RELAY_URL")

TMP_OUT="${OUT_FILE}.tmp.$$"
mkdir -p "$(dirname "$OUT_FILE")"

{
	cat <<'EOF'
global:
  resolve_timeout: 5m

route:
  group_by: ['alertname', 'job']
  group_wait: 30s
  group_interval: 5m
  repeat_interval: 4h
  receiver: 'feishu-only'
  routes:
    - matchers:
        - severity="critical"
      receiver: 'critical-dual'
      group_wait: 15s
      repeat_interval: 1h
    - matchers:
        - severity="warning"
      receiver: 'feishu-only'
      group_wait: 30s
      repeat_interval: 4h
    - matchers:
        - severity="info"
      receiver: 'null'

inhibit_rules:
  - source_matchers:
      - alertname=~"OriRedirectorDown|OriConsoleDown|OriWorkerDown"
    target_matchers:
      - severity="warning"
    equal: ['job']
  - source_matchers:
      - alertname="OriRedirectorDown"
    target_matchers:
      - alertname="OriRedirectHighLatency"
  - source_matchers:
      - alertname="OriHigh5xxRate"
    target_matchers:
      - alertname="OriLowTraffic5xxSpike"
    equal: ['job']
  - source_matchers:
      - alertname="OriClickRecorderStopped"
    target_matchers:
      - alertname="OriClicksLost"

receivers:
  - name: 'null'

  - name: 'feishu-only'
    webhook_configs:
EOF
	printf '      - url: %s\n' "$Q_FEISHU_URL"
	cat <<'EOF'
        send_resolved: true
        max_alerts: 20

  - name: 'critical-dual'
    webhook_configs:
EOF
	printf '      - url: %s\n' "$Q_FEISHU_URL"
	cat <<'EOF'
        send_resolved: true
        max_alerts: 20
EOF
} >"$TMP_OUT"

if [ "$SMTP_ENABLED" -eq 1 ]; then
	Q_TO=$(yaml_quote "$SMTP_TO")
	Q_FROM=$(yaml_quote "$SMTP_FROM")
	Q_SMARTHOST=$(yaml_quote "$SMTP_SMARTHOST")
	# Alertmanager v0.28.1 dials implicit TLS (tls.Dial) whenever smarthost port is 465,
	# then still demands STARTTLS if require_tls is true, causing SMTPS servers to reject it.
	SMTP_EFFECTIVE_REQUIRE_TLS="$SMTP_REQUIRE_TLS"
	case "$SMTP_SMARTHOST" in
	*:465)
		if [ "$SMTP_REQUIRE_TLS" = "true" ]; then
			echo "render-config.sh: INFO port 465 uses implicit TLS in Alertmanager; setting require_tls=false to skip incompatible STARTTLS check" >&2
		fi
		SMTP_EFFECTIVE_REQUIRE_TLS="false"
		;;
	esac
	{
		printf '    email_configs:\n'
		printf '      - to: %s\n' "$Q_TO"
		printf '        from: %s\n' "$Q_FROM"
		printf '        smarthost: %s\n' "$Q_SMARTHOST"
		printf '        require_tls: %s\n' "$SMTP_EFFECTIVE_REQUIRE_TLS"
		printf '        send_resolved: true\n'
		printf '        headers:\n'
		printf "          Subject: '[Ori {{ .Status | toUpper }}] {{ .CommonLabels.severity | toUpper }} {{ .GroupLabels.alertname }}'\n"
		if [ -n "$SMTP_USERNAME" ]; then
			Q_USER=$(yaml_quote "$SMTP_USERNAME")
			printf '        auth_username: %s\n' "$Q_USER"
		fi
		if [ -n "$SMTP_PASSWORD" ]; then
			mkdir -p "$(dirname "$PASS_FILE")"
			(
				umask 077
				printf '%s' "$SMTP_PASSWORD" >"$PASS_FILE"
			)
			Q_PASS_FILE=$(yaml_quote "$PASS_FILE")
			printf '        auth_password_file: %s\n' "$Q_PASS_FILE"
		fi
	} >>"$TMP_OUT"
fi

mv -f "$TMP_OUT" "$OUT_FILE"

if [ "$RENDER_ONLY" -eq 1 ]; then
	exit 0
fi

exec /bin/alertmanager \
	--config.file="$OUT_FILE" \
	--storage.path=/alertmanager \
	--web.listen-address=:9093 \
	"$@"
