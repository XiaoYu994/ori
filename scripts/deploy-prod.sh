#!/usr/bin/env bash
# 生产环境滚动发布脚本（在目标服务器上以 stdin 或本地文件执行）。
# 流程：校验参数与目录 -> (可选)拉取镜像 -> 先迁库 -> 原子替换 .env.prod ORI_IMAGE -> 仅重建应用容器 -> 公网冒烟 -> 失败自动回滚。
set -euo pipefail

NEW_IMAGE=""
DEPLOY_DIR="/opt/ori/deploy/prod"
PULL_IMAGE=0
SKIP_SMOKE=0

usage() {
	cat <<'EOF'
Usage: deploy-prod.sh --image <image_ref> [--deploy-dir <dir>] [--pull] [--skip-smoke]
EOF
}

log() {
	printf '[%s] %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*"
}

die() {
	printf '[%s] ERROR: %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" >&2
	exit 1
}

while [ "$#" -gt 0 ]; do
	case "$1" in
	--image)
		[ "$#" -ge 2 ] || die "--image requires a value"
		NEW_IMAGE="$2"
		shift 2
		;;
	--deploy-dir)
		[ "$#" -ge 2 ] || die "--deploy-dir requires a value"
		DEPLOY_DIR="$2"
		shift 2
		;;
	--pull)
		PULL_IMAGE=1
		shift
		;;
	--skip-smoke)
		SKIP_SMOKE=1
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		die "unknown argument: $1"
		;;
	esac
done

[ -n "$NEW_IMAGE" ] || die "--image is required"

COMPOSE_FILE="${DEPLOY_DIR}/docker-compose.prod.yml"
ENV_FILE="${DEPLOY_DIR}/.env.prod"

[ -f "$COMPOSE_FILE" ] || die "compose file not found: $COMPOSE_FILE"
[ -f "$ENV_FILE" ] || die "env file not found: $ENV_FILE"

read_env_var() {
	local key="$1"
	awk -F= -v k="$key" '
		$0 !~ /^[[:space:]]*#/ && $1 == k {
			sub(/^[^=]*=/, "", $0)
			val = $0
		}
		END {
			gsub(/\r/, "", val)
			gsub(/^[[:space:]]+|[[:space:]]+$/, "", val)
			if ((val ~ /^".*"$/) || (val ~ /^'\''.*'\''$/)) {
				val = substr(val, 2, length(val) - 2)
			}
			print val
		}
	' "$ENV_FILE"
}

set_env_image() {
	local target_image="$1"
	local tmp_file
	tmp_file="$(mktemp "${DEPLOY_DIR}/.env.prod.tmp.XXXXXX")"
	chmod 600 "$tmp_file"
	if ! awk -v img="$target_image" '
		BEGIN { updated = 0 }
		/^ORI_IMAGE=/ {
			if (!updated) {
				print "ORI_IMAGE=" img
				updated = 1
			}
			next
		}
		{ print }
		END {
			if (!updated) {
				print "ORI_IMAGE=" img
			}
		}
	' "$ENV_FILE" >"$tmp_file"; then
		rm -f "$tmp_file"
		die "failed to update ORI_IMAGE in ${ENV_FILE}"
	fi
	chmod 600 "$tmp_file"
	mv -f "$tmp_file" "$ENV_FILE"
}

PREV_IMAGE="$(read_env_var "ORI_IMAGE")"
ORI_CONSOLE_HOST="$(read_env_var "ORI_CONSOLE_HOST")"
ORI_PUBLIC_HOST="$(read_env_var "ORI_PUBLIC_HOST")"

log "Deploy target: image=${NEW_IMAGE}, prev_image=${PREV_IMAGE:-<none>}, dir=${DEPLOY_DIR}"

if [ "$PULL_IMAGE" -eq 1 ]; then
	log "Pulling image ${NEW_IMAGE} ..."
	docker pull "$NEW_IMAGE" </dev/null
fi

docker image inspect "$NEW_IMAGE" >/dev/null 2>&1 </dev/null || die "image not present locally: $NEW_IMAGE"

dc() {
	docker compose --project-directory "$DEPLOY_DIR" -f "$COMPOSE_FILE" --env-file "$ENV_FILE" "$@" </dev/null
}

rollback() {
	local reason="$1"
	log "ROLLBACK triggered: ${reason}"
	if [ -n "$PREV_IMAGE" ] && [ "$PREV_IMAGE" != "$NEW_IMAGE" ]; then
		set_env_image "$PREV_IMAGE"
		if dc up -d --no-deps --wait --wait-timeout 90 redirector console worker; then
			log "ROLLBACK succeeded: restored ORI_IMAGE=${PREV_IMAGE}"
		else
			log "ROLLBACK warning: compose up failed while restoring ${PREV_IMAGE}"
		fi
	else
		log "ROLLBACK skipped: previous image equals target or is empty (${PREV_IMAGE:-<none>})"
	fi
	exit 1
}

dump_health_diagnostics() {
	local svc cids cid
	for svc in redirector console worker; do
		cids="$(dc ps -q "$svc" || true)"
		while IFS= read -r cid; do
			[ -n "$cid" ] || continue
			docker inspect --format '{{.Name}} status={{.State.Status}}{{if .State.Health}} health={{.State.Health.Status}} streak={{.State.Health.FailingStreak}}{{range .State.Health.Log}} | exit={{.ExitCode}} {{printf "%q" .Output}}{{end}}{{end}}' "$cid" >&2 </dev/null || true
		done <<<"$cids"
	done
}

# 1. 先运行数据库迁移；失败时直接中止，不影响正在服务的旧业务容器。
log "Step 1/4: running database migration (migrate up) with ${NEW_IMAGE} ..."
ORI_IMAGE="$NEW_IMAGE" dc run -T --rm --no-deps migrate

# 2. 迁移成功后原子写入新镜像版本到 .env.prod（保持 600 权限）。
log "Step 2/4: updating ORI_IMAGE in .env.prod ..."
set_env_image "$NEW_IMAGE"

# 3. 仅重建应用容器（不重启 postgres / redis / caddy / prometheus / grafana / node-exporter）。
log "Step 3/4: recreating application services (redirector, console, worker) ..."
if ! dc up -d --no-deps --wait --wait-timeout 90 redirector console worker; then
	dump_health_diagnostics
	dc logs --tail=30 redirector console worker >&2 || true
	rollback "application container recreate or healthcheck failed"
fi

# 4. 校验服务健康状态与公网入口冒烟。
log "Step 4/4: verifying container health and HTTPS endpoints ..."
for svc in redirector console worker; do
	cids="$(dc ps -q "$svc")"
	[ -n "$cids" ] || {
		dc logs --tail=30 "$svc" >&2 || true
		rollback "no running container found for service ${svc}"
	}
	while IFS= read -r cid; do
		[ -n "$cid" ] || continue
		status="$(docker inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' "$cid" </dev/null)"
		if [ "$status" != "healthy" ] && [ "$status" != "running" ]; then
			docker logs --tail=30 "$cid" >&2 </dev/null || true
			rollback "container ${cid} (${svc}) status is ${status}"
		fi
	done <<<"$cids"
done

if [ "$SKIP_SMOKE" -eq 0 ] && [ -n "$ORI_CONSOLE_HOST" ]; then
	check_http_status() {
		local url="$1"
		local expected="$2"
		local _ code
		for _ in 1 2 3 4 5; do
			code="$(curl -sS -o /dev/null --connect-timeout 5 --max-time 10 -w '%{http_code}' "$url" </dev/null || echo "000")"
			if [ "$code" = "$expected" ]; then
				return 0
			fi
			sleep 2
		done
		printf 'smoke check failed for %s: expected HTTP %s, got %s\n' "$url" "$expected" "$code" >&2
		return 1
	}

	if ! check_http_status "https://${ORI_CONSOLE_HOST}/api/v1/capabilities" "200" \
		|| ! check_http_status "https://${ORI_CONSOLE_HOST}/" "200" \
		|| ! check_http_status "https://${ORI_CONSOLE_HOST}/metrics" "404"; then
		dc logs --tail=30 redirector console worker >&2 || true
		rollback "post-deploy HTTPS smoke verification failed"
	fi
	log "HTTPS smoke check passed (console=${ORI_CONSOLE_HOST}, public=${ORI_PUBLIC_HOST:-<unset>})"
elif [ "$SKIP_SMOKE" -eq 1 ]; then
	log "HTTPS smoke check skipped (--skip-smoke)"
else
	log "HTTPS smoke check skipped (ORI_CONSOLE_HOST empty)"
fi

# 5. 安全清理 7 天前的悬空镜像（保留 PREV_IMAGE 与运行中镜像，保证随时可快回滚）。
docker image prune -f --filter "until=168h" >/dev/null 2>&1 </dev/null || true

log "Deploy completed successfully: ORI_IMAGE=${NEW_IMAGE}"
