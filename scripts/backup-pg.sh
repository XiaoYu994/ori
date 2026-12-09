#!/usr/bin/env bash
# 单机内置 PostgreSQL 自动备份脚本：
# 1. 在 postgres 容器内执行 pg_dump --format=custom 并立即用 pg_restore --list 校验归档完整性；
# 2. 生成相对文件名 .sha256，支持 rclone / 自定义命令异地同步；
# 3. 按保留天数与最少保留份数安全裁剪旧备份；
# 4. 无论成败均原子写出 Prometheus textfile 指标（chmod 644 供 node-exporter 读取）。
set -euo pipefail

DEPLOY_DIR="/opt/ori/deploy/prod"
COMPOSE_FILE=""
ENV_FILE=""
BACKUP_DIR=""
METRICS_DIR=""
RETENTION_DAYS_ARG=""
MIN_KEEP_ARG=""
PROJECT_NAME=""
PREFIX="ori"
SNAPSHOT_ONLY=0

usage() {
	cat <<'EOF'
Usage: backup-pg.sh [options]
  --deploy-dir <dir>      Deploy directory (default: /opt/ori/deploy/prod)
  --compose-file <path>   Override compose file path
  --env-file <path>       Override .env.prod file path
  --backup-dir <dir>      Backup output directory (default: <deploy-dir>/backups/pg)
  --metrics-dir <dir>     node-exporter textfile directory (default: <deploy-dir>/metrics)
  --retention-days <N>    Override BACKUP_RETENTION_DAYS (default: 14)
  --min-keep <N>          Override BACKUP_MIN_KEEP (default: 3)
  --project-name <name>   Optional docker compose project name
  --prefix <prefix>       Dump filename prefix (default: ori)
  --snapshot-only         Take local verified snapshot only (skip metrics, remote upload, and retention pruning)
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
	--deploy-dir)
		[ "$#" -ge 2 ] || die "--deploy-dir requires a value"
		DEPLOY_DIR="$2"
		shift 2
		;;
	--compose-file)
		[ "$#" -ge 2 ] || die "--compose-file requires a value"
		COMPOSE_FILE="$2"
		shift 2
		;;
	--env-file)
		[ "$#" -ge 2 ] || die "--env-file requires a value"
		ENV_FILE="$2"
		shift 2
		;;
	--backup-dir)
		[ "$#" -ge 2 ] || die "--backup-dir requires a value"
		BACKUP_DIR="$2"
		shift 2
		;;
	--metrics-dir)
		[ "$#" -ge 2 ] || die "--metrics-dir requires a value"
		METRICS_DIR="$2"
		shift 2
		;;
	--retention-days)
		[ "$#" -ge 2 ] || die "--retention-days requires a value"
		RETENTION_DAYS_ARG="$2"
		shift 2
		;;
	--min-keep)
		[ "$#" -ge 2 ] || die "--min-keep requires a value"
		MIN_KEEP_ARG="$2"
		shift 2
		;;
	--project-name)
		[ "$#" -ge 2 ] || die "--project-name requires a value"
		PROJECT_NAME="$2"
		shift 2
		;;
	--prefix)
		[ "$#" -ge 2 ] || die "--prefix requires a value"
		PREFIX="$2"
		shift 2
		;;
	--snapshot-only)
		SNAPSHOT_ONLY=1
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

COMPOSE_FILE="${COMPOSE_FILE:-${DEPLOY_DIR}/docker-compose.prod.yml}"
ENV_FILE="${ENV_FILE:-${DEPLOY_DIR}/.env.prod}"
BACKUP_DIR="${BACKUP_DIR:-${DEPLOY_DIR}/backups/pg}"
METRICS_DIR="${METRICS_DIR:-${DEPLOY_DIR}/metrics}"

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

PG_USER="$(read_env_var "POSTGRES_USER")"
PG_USER="${PG_USER:-ori}"
PG_DB="$(read_env_var "POSTGRES_DB")"
PG_DB="${PG_DB:-ori}"
RETENTION_DAYS="${RETENTION_DAYS_ARG:-$(read_env_var "BACKUP_RETENTION_DAYS")}"
RETENTION_DAYS="${RETENTION_DAYS:-14}"
MIN_KEEP="${MIN_KEEP_ARG:-$(read_env_var "BACKUP_MIN_KEEP")}"
MIN_KEEP="${MIN_KEEP:-3}"
RCLONE_REMOTE="$(read_env_var "BACKUP_RCLONE_REMOTE")"
UPLOAD_CMD="$(read_env_var "BACKUP_UPLOAD_CMD")"

case "$PREFIX" in
'' | *[!A-Za-z0-9_-]*) die "unsafe --prefix value: '$PREFIX'" ;;
esac
case "$RETENTION_DAYS" in
'' | *[!0-9]*) die "BACKUP_RETENTION_DAYS must be a non-negative integer, got '$RETENTION_DAYS'" ;;
esac
case "$MIN_KEEP" in
'' | *[!0-9]*) die "BACKUP_MIN_KEEP must be a non-negative integer, got '$MIN_KEEP'" ;;
esac

mkdir -p "$BACKUP_DIR"
chmod 750 "$BACKUP_DIR"

METRICS_FILE="${METRICS_DIR}/ori_pg_backup.prom"
PREV_SUCCESS_TS=0
if [ "$SNAPSHOT_ONLY" -eq 0 ]; then
	mkdir -p "$METRICS_DIR"
	chmod 755 "$METRICS_DIR"
	if [ -f "$METRICS_FILE" ]; then
		parsed_prev="$(awk '/^ori_pg_backup_last_success_timestamp_seconds[[:space:]]+/ {print $2; exit}' "$METRICS_FILE" 2>/dev/null || true)"
		case "$parsed_prev" in
		'' | *[!0-9]*) PREV_SUCCESS_TS=0 ;;
		*) PREV_SUCCESS_TS="$parsed_prev" ;;
		esac
	fi
fi

START_TS="$(date +%s)"
BACKUP_OK=0
DUMP_SIZE=0
TMP_DUMP=""

cleanup_and_write_metrics() {
	set +e
	if [ -n "$TMP_DUMP" ] && [ -f "$TMP_DUMP" ]; then
		rm -f "$TMP_DUMP"
	fi
	if [ "$SNAPSHOT_ONLY" -eq 1 ]; then
		return 0
	fi
	local end_ts duration success_ts metrics_tmp
	end_ts="$(date +%s)"
	duration=$((end_ts - START_TS))
	if [ "$duration" -lt 0 ]; then
		duration=0
	fi
	if [ "$BACKUP_OK" -eq 1 ]; then
		success_ts="$end_ts"
	else
		success_ts="$PREV_SUCCESS_TS"
	fi
	metrics_tmp="${METRICS_FILE}.tmp.$$"
	{
		printf '# HELP ori_pg_backup_last_run_timestamp_seconds Unix timestamp of the last PostgreSQL backup attempt.\n'
		printf '# TYPE ori_pg_backup_last_run_timestamp_seconds gauge\n'
		printf 'ori_pg_backup_last_run_timestamp_seconds %s\n' "$end_ts"
		printf '# HELP ori_pg_backup_last_success Whether the last PostgreSQL backup succeeded (1=success, 0=failure).\n'
		printf '# TYPE ori_pg_backup_last_success gauge\n'
		printf 'ori_pg_backup_last_success %s\n' "$BACKUP_OK"
		printf '# HELP ori_pg_backup_last_success_timestamp_seconds Unix timestamp of the last successful PostgreSQL backup.\n'
		printf '# TYPE ori_pg_backup_last_success_timestamp_seconds gauge\n'
		printf 'ori_pg_backup_last_success_timestamp_seconds %s\n' "$success_ts"
		printf '# HELP ori_pg_backup_last_duration_seconds Duration in seconds of the last PostgreSQL backup attempt.\n'
		printf '# TYPE ori_pg_backup_last_duration_seconds gauge\n'
		printf 'ori_pg_backup_last_duration_seconds %s\n' "$duration"
		printf '# HELP ori_pg_backup_last_size_bytes Size in bytes of the last PostgreSQL backup archive.\n'
		printf '# TYPE ori_pg_backup_last_size_bytes gauge\n'
		printf 'ori_pg_backup_last_size_bytes %s\n' "$DUMP_SIZE"
	} >"$metrics_tmp"
	chmod 644 "$metrics_tmp"
	mv -f "$metrics_tmp" "$METRICS_FILE"
}
trap cleanup_and_write_metrics EXIT

dc() {
	local args=(--project-directory "$DEPLOY_DIR" -f "$COMPOSE_FILE" --env-file "$ENV_FILE" --profile local-db)
	if [ -n "$PROJECT_NAME" ]; then
		args+=(-p "$PROJECT_NAME")
	fi
	docker compose "${args[@]}" "$@" </dev/null
}

UTC_TS="$(date -u +%Y%m%dT%H%M%SZ)"
DUMP_NAME="${PREFIX}-${UTC_TS}.dump"
TMP_DUMP="${BACKUP_DIR}/${DUMP_NAME}.tmp.$$"
FINAL_DUMP="${BACKUP_DIR}/${DUMP_NAME}"
SHA_FILE="${FINAL_DUMP}.sha256"

if [ -e "$FINAL_DUMP" ]; then
	DUMP_NAME="${PREFIX}-${UTC_TS}-$$.dump"
	TMP_DUMP="${BACKUP_DIR}/${DUMP_NAME}.tmp.$$"
	FINAL_DUMP="${BACKUP_DIR}/${DUMP_NAME}"
	SHA_FILE="${FINAL_DUMP}.sha256"
fi

log "Starting PostgreSQL backup: db=${PG_DB}, user=${PG_USER}, target=${FINAL_DUMP}"

(
	umask 077
	dc exec -T postgres sh -eu -c \
		'PGPASSWORD="${POSTGRES_PASSWORD:-}" exec pg_dump -U "$1" -d "$2" --format=custom --compress=6' \
		_ "$PG_USER" "$PG_DB" >"$TMP_DUMP"
)

[ -s "$TMP_DUMP" ] || die "pg_dump produced empty file: $TMP_DUMP"

log "Verifying backup archive integrity with pg_restore --list ..."
docker compose \
	--project-directory "$DEPLOY_DIR" \
	-f "$COMPOSE_FILE" \
	--env-file "$ENV_FILE" \
	--profile local-db \
	${PROJECT_NAME:+-p "$PROJECT_NAME"} \
	exec -T postgres pg_restore --list <"$TMP_DUMP" >/dev/null

chmod 600 "$TMP_DUMP"
mv -f "$TMP_DUMP" "$FINAL_DUMP"
TMP_DUMP=""

(
	umask 077
	cd "$BACKUP_DIR"
	sha256sum "$DUMP_NAME" >"${DUMP_NAME}.sha256"
)

DUMP_SIZE="$(wc -c <"$FINAL_DUMP" | tr -d '[:space:]')"
log "Backup archive verified: size=${DUMP_SIZE} bytes, sha256=$(cut -d' ' -f1 "$SHA_FILE")"

if [ "$SNAPSHOT_ONLY" -eq 0 ]; then
	if [ -n "$RCLONE_REMOTE" ]; then
		command -v rclone >/dev/null 2>&1 || die "BACKUP_RCLONE_REMOTE is set but rclone is not installed"
		log "Uploading backup to rclone remote: ${RCLONE_REMOTE}"
		rclone copy "$FINAL_DUMP" "$RCLONE_REMOTE"
		rclone copy "$SHA_FILE" "$RCLONE_REMOTE"
	fi

	if [ -n "$UPLOAD_CMD" ]; then
		log "Running custom BACKUP_UPLOAD_CMD ..."
		BACKUP_FILE="$FINAL_DUMP" BACKUP_SHA256_FILE="$SHA_FILE" bash -c "$UPLOAD_CMD"
	fi

	# Retention pruning: keep at least MIN_KEEP newest dumps matching this prefix's UTC timestamp format
	# (never prune pre-restore safety snapshots such as ori-pre-restore-*.dump).
	if [ "$RETENTION_DAYS" -gt 0 ]; then
		cutoff_epoch=$((START_TS - RETENTION_DAYS * 86400))
		mapfile -t dump_files < <(
			find "$BACKUP_DIR" -maxdepth 1 -type f \
				-name "${PREFIX}-[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]T[0-9][0-9][0-9][0-9][0-9][0-9]Z*.dump" \
				-exec stat -c '%Y %n' {} + 2>/dev/null |
				sort -rn |
				cut -d' ' -f2-
		)
		for idx in "${!dump_files[@]}"; do
			if [ "$idx" -lt "$MIN_KEEP" ]; then
				continue
			fi
			f="${dump_files[$idx]}"
			mtime="$(stat -c '%Y' "$f" 2>/dev/null || echo "$START_TS")"
			if [ "$mtime" -lt "$cutoff_epoch" ]; then
				log "Pruning expired backup: $f"
				rm -f -- "$f" "${f}.sha256"
			fi
		done
	fi
fi

BACKUP_OK=1
log "PostgreSQL backup completed successfully"
