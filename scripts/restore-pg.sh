#!/usr/bin/env bash
# 单机内置 PostgreSQL 安全恢复与无损演练脚本：
# - --drill：在隔离临时库恢复并校验 schema_migrations、表行数与 ori_tenant RLS 策略，结束后自动清理；
# - --yes：停写应用容器 -> 预备份 -> 幂等创建 ori_tenant 角色 -> 重建目标库 -> pg_restore -> 校验 RLS -> 拉起应用。
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEPLOY_DIR="/opt/ori/deploy/prod"
COMPOSE_FILE=""
ENV_FILE=""
DUMP_FILE=""
PROJECT_NAME=""
DRILL_MODE=0
CONFIRMED=0
SKIP_PRE_BACKUP=0
NO_RESTART=0

usage() {
	cat <<'EOF'
Usage: restore-pg.sh --file <backup.dump> (--drill | --yes) [options]
  --file <path.dump>      Path to pg_dump custom-format archive (required)
  --drill                 Non-destructive drill into temporary database and verify RLS
  --yes                   Confirm destructive production database restore
  --deploy-dir <dir>      Deploy directory (default: /opt/ori/deploy/prod)
  --compose-file <path>   Override compose file path
  --env-file <path>       Override .env.prod file path
  --project-name <name>   Optional docker compose project name
  --skip-pre-backup       Skip automatic pre-restore snapshot in --yes mode
  --no-restart            Do not restart redirector/console/worker after --yes restore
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
	--file)
		[ "$#" -ge 2 ] || die "--file requires a path"
		DUMP_FILE="$2"
		shift 2
		;;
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
	--project-name)
		[ "$#" -ge 2 ] || die "--project-name requires a value"
		PROJECT_NAME="$2"
		shift 2
		;;
	--drill)
		DRILL_MODE=1
		shift
		;;
	--yes)
		CONFIRMED=1
		shift
		;;
	--skip-pre-backup)
		SKIP_PRE_BACKUP=1
		shift
		;;
	--no-restart)
		NO_RESTART=1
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

[ -n "$DUMP_FILE" ] || die "--file is required"
[ -s "$DUMP_FILE" ] || die "backup file not found or empty: $DUMP_FILE"

if [ "$DRILL_MODE" -eq 1 ] && [ "$CONFIRMED" -eq 1 ]; then
	die "--drill and --yes are mutually exclusive"
fi
if [ "$DRILL_MODE" -eq 0 ] && [ "$CONFIRMED" -eq 0 ]; then
	die "specify --drill for a non-destructive drill or --yes for production restore"
fi

COMPOSE_FILE="${COMPOSE_FILE:-${DEPLOY_DIR}/docker-compose.prod.yml}"
ENV_FILE="${ENV_FILE:-${DEPLOY_DIR}/.env.prod}"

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

case "$PG_DB" in
'' | *[!A-Za-z0-9_]*) die "unsafe POSTGRES_DB identifier: '$PG_DB'" ;;
esac

dc() {
	local args=(--project-directory "$DEPLOY_DIR" -f "$COMPOSE_FILE" --env-file "$ENV_FILE" --profile local-db)
	if [ -n "$PROJECT_NAME" ]; then
		args+=(-p "$PROJECT_NAME")
	fi
	docker compose "${args[@]}" "$@" </dev/null
}

run_psql() {
	local target_db="$1"
	local sql="$2"
	dc exec -T postgres sh -eu -c \
		'PGPASSWORD="${POSTGRES_PASSWORD:-}" exec psql -v ON_ERROR_STOP=1 -U "$1" -d "$2" -c "$3"' \
		_ "$PG_USER" "$target_db" "$sql"
}

ensure_ori_tenant_role() {
	log "Ensuring cluster role ori_tenant exists and is granted to ${PG_USER} ..."
	run_psql "postgres" "
DO \$\$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'ori_tenant') THEN
        CREATE ROLE ori_tenant NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOBYPASSRLS;
    END IF;
    EXECUTE format('GRANT ori_tenant TO %I', current_user);
END \$\$;
" >/dev/null
}

verify_restored_db() {
	local target_db="$1"
	log "Verifying migration state, core tables, and RLS isolation on ${target_db} ..."
	run_psql "$target_db" "
DO \$\$
DECLARE
    v_mig_count INT;
    v_version BIGINT;
    v_dirty BOOLEAN;
    v_table TEXT;
    v_rls_enabled BOOLEAN;
    v_rls_tables TEXT[] := ARRAY[
        'tenants', 'domains', 'links', 'link_clicks_daily', 'tenant_dimension_daily',
        'tags', 'link_tags', 'api_keys', 'memberships', 'invitations', 'audit_logs',
        'webhooks', 'webhook_deliveries', 'idempotency_keys', 'import_jobs',
        'import_job_errors', 'jobs'
    ];
BEGIN
    SELECT count(*) INTO v_mig_count FROM schema_migrations;
    IF v_mig_count <> 1 THEN
        RAISE EXCEPTION 'schema_migrations verification failed: expected 1 row, got %', v_mig_count;
    END IF;
    SELECT version, dirty INTO v_version, v_dirty FROM schema_migrations;
    IF v_version IS NULL OR v_version <= 0 OR v_dirty THEN
        RAISE EXCEPTION 'schema_migrations verification failed: version=%, dirty=%', v_version, v_dirty;
    END IF;

    FOREACH v_table IN ARRAY v_rls_tables LOOP
        SELECT c.relrowsecurity
        INTO v_rls_enabled
        FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relname = v_table;
        IF NOT FOUND OR NOT v_rls_enabled THEN
            RAISE EXCEPTION 'RLS verification failed: public.% missing or relrowsecurity disabled', v_table;
        END IF;
    END LOOP;
END \$\$;
SELECT version, dirty FROM schema_migrations;
SELECT
    (SELECT count(*) FROM tenants) AS tenants_count,
    (SELECT count(*) FROM users) AS users_count,
    (SELECT count(*) FROM links) AS links_count;
BEGIN;
SET LOCAL ROLE ori_tenant;
SELECT set_config('app.tenant_id', '0', true);
DO \$\$
DECLARE
    v_probe BIGINT;
BEGIN
    SELECT count(*) INTO v_probe FROM public.links;
    IF v_probe <> 0 THEN
        RAISE EXCEPTION 'RLS isolation probe failed: ori_tenant saw % rows for tenant_id=0', v_probe;
    END IF;
END \$\$;
ROLLBACK;
"
}

if [ -f "${DUMP_FILE}.sha256" ]; then
	log "Verifying SHA-256 checksum (${DUMP_FILE}.sha256) ..."
	(
		cd "$(dirname "$DUMP_FILE")"
		sha256sum -c "$(basename "${DUMP_FILE}.sha256")"
	)
fi

log "Validating backup archive structure with pg_restore --list ..."
docker compose \
	--project-directory "$DEPLOY_DIR" \
	-f "$COMPOSE_FILE" \
	--env-file "$ENV_FILE" \
	--profile local-db \
	${PROJECT_NAME:+-p "$PROJECT_NAME"} \
	exec -T postgres pg_restore --list <"$DUMP_FILE" >/dev/null

if [ "$DRILL_MODE" -eq 1 ]; then
	DRILL_DB="ori_restore_drill_$$"
	cleanup_drill() {
		set +e
		log "Cleaning up temporary drill database ${DRILL_DB} ..."
		run_psql "postgres" "DROP DATABASE IF EXISTS \"${DRILL_DB}\" WITH (FORCE);" >/dev/null 2>&1
	}
	trap cleanup_drill EXIT

	ensure_ori_tenant_role
	log "Creating temporary drill database ${DRILL_DB} ..."
	run_psql "postgres" "CREATE DATABASE \"${DRILL_DB}\";" >/dev/null

	log "Restoring archive into ${DRILL_DB} (preserving ori_tenant privileges) ..."
	docker compose \
		--project-directory "$DEPLOY_DIR" \
		-f "$COMPOSE_FILE" \
		--env-file "$ENV_FILE" \
		--profile local-db \
		${PROJECT_NAME:+-p "$PROJECT_NAME"} \
		exec -T postgres sh -eu -c \
		'PGPASSWORD="${POSTGRES_PASSWORD:-}" exec pg_restore -U "$1" -d "$2" --no-owner --exit-on-error' \
		_ "$PG_USER" "$DRILL_DB" <"$DUMP_FILE"

	verify_restored_db "$DRILL_DB"
	log "Non-destructive restore drill succeeded (${DUMP_FILE})"
	exit 0
fi

log "Stopping application services before destructive restore ..."
dc stop redirector console worker || true

if [ "$SKIP_PRE_BACKUP" -eq 0 ]; then
	log "Taking pre-restore safety snapshot ..."
	pre_args=(
		--deploy-dir "$DEPLOY_DIR"
		--compose-file "$COMPOSE_FILE"
		--env-file "$ENV_FILE"
		--prefix "ori-pre-restore"
		--snapshot-only
	)
	if [ -n "$PROJECT_NAME" ]; then
		pre_args+=(--project-name "$PROJECT_NAME")
	fi
	"${SCRIPT_DIR}/backup-pg.sh" "${pre_args[@]}"
fi

ensure_ori_tenant_role

log "Recreating target database ${PG_DB} ..."
run_psql "postgres" "DROP DATABASE IF EXISTS \"${PG_DB}\" WITH (FORCE);" >/dev/null
run_psql "postgres" "CREATE DATABASE \"${PG_DB}\";" >/dev/null

log "Restoring ${DUMP_FILE} into ${PG_DB} ..."
docker compose \
	--project-directory "$DEPLOY_DIR" \
	-f "$COMPOSE_FILE" \
	--env-file "$ENV_FILE" \
	--profile local-db \
	${PROJECT_NAME:+-p "$PROJECT_NAME"} \
	exec -T postgres sh -eu -c \
	'PGPASSWORD="${POSTGRES_PASSWORD:-}" exec pg_restore -U "$1" -d "$2" --no-owner --exit-on-error' \
	_ "$PG_USER" "$PG_DB" <"$DUMP_FILE"

verify_restored_db "$PG_DB"

if [ "$NO_RESTART" -eq 0 ]; then
	log "Starting application services (redirector, console, worker) ..."
	dc up -d --no-deps --wait --wait-timeout 90 redirector console worker
fi

log "Production restore completed successfully (${PG_DB})"
