-- 为最小权限运行角色（如 ori_app）提供受白名单约束的按月分区预建与过期整月清理 SECURITY DEFINER 助手函数，
-- 使部署按 docs/runbook.md 拆分 ori_migrate（建表属主）与 ori_app（纯 DML）后 console worker 仍可维护月分区。
SET lock_timeout = '3s';

CREATE OR REPLACE FUNCTION ori_ensure_monthly_partition(
    p_parent TEXT,
    p_year INT,
    p_month INT
) RETURNS BOOLEAN
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = public, pg_temp
AS $$
DECLARE
    v_is_date BOOLEAN;
    v_child   TEXT;
    v_start   DATE;
    v_end     DATE;
    v_from    TEXT;
    v_to      TEXT;
BEGIN
    IF p_parent IN ('link_clicks_daily', 'link_dimension_daily', 'link_visitors_daily', 'tenant_dimension_daily') THEN
        v_is_date := TRUE;
    ELSIF p_parent IN ('link_clicks_hourly', 'audit_logs') THEN
        v_is_date := FALSE;
    ELSE
        RAISE EXCEPTION 'unsupported partitioned parent table: %', COALESCE(p_parent, '<null>');
    END IF;

    IF p_year IS NULL OR p_year < 2000 OR p_year > 2100 OR p_month IS NULL OR p_month < 1 OR p_month > 12 THEN
        RAISE EXCEPTION 'invalid partition year/month: %/%', p_year, p_month;
    END IF;

    v_child := p_parent || '_' || lpad(p_year::text, 4, '0') || '_' || lpad(p_month::text, 2, '0');
    v_start := make_date(p_year, p_month, 1);
    v_end   := (v_start + interval '1 month')::date;

    IF v_is_date THEN
        v_from := to_char(v_start, 'YYYY-MM-DD');
        v_to   := to_char(v_end, 'YYYY-MM-DD');
    ELSE
        v_from := to_char(v_start, 'YYYY-MM-DD') || ' 00:00:00+00';
        v_to   := to_char(v_end, 'YYYY-MM-DD') || ' 00:00:00+00';
    END IF;

    SET LOCAL lock_timeout = '3s';
    PERFORM pg_advisory_xact_lock(hashtext(v_child));

    IF to_regclass(format('%I.%I', 'public', v_child)) IS NOT NULL THEN
        RETURN FALSE;
    END IF;

    BEGIN
        EXECUTE format(
            'CREATE TABLE IF NOT EXISTS %I.%I PARTITION OF %I.%I FOR VALUES FROM (%L) TO (%L)',
            'public', v_child, 'public', p_parent, v_from, v_to
        );
    EXCEPTION
        WHEN unique_violation OR duplicate_table THEN
            RETURN FALSE;
    END;

    RETURN TRUE;
END;
$$;

CREATE OR REPLACE FUNCTION ori_drop_monthly_partition(
    p_parent TEXT,
    p_year INT,
    p_month INT
) RETURNS BOOLEAN
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = public, pg_temp
AS $$
DECLARE
    v_child TEXT;
BEGIN
    IF p_parent NOT IN (
        'link_clicks_daily', 'link_dimension_daily', 'link_visitors_daily',
        'tenant_dimension_daily', 'link_clicks_hourly', 'audit_logs'
    ) THEN
        RAISE EXCEPTION 'unsupported partitioned parent table: %', COALESCE(p_parent, '<null>');
    END IF;

    IF p_year IS NULL OR p_year < 2000 OR p_year > 2100 OR p_month IS NULL OR p_month < 1 OR p_month > 12 THEN
        RAISE EXCEPTION 'invalid partition year/month: %/%', p_year, p_month;
    END IF;

    -- 严格按 YYYY_MM 生成子表名，物理上不可能触碰 *_default 兜底分区或任意非分区表。
    v_child := p_parent || '_' || lpad(p_year::text, 4, '0') || '_' || lpad(p_month::text, 2, '0');

    SET LOCAL lock_timeout = '3s';
    PERFORM pg_advisory_xact_lock(hashtext(v_child));

    IF to_regclass(format('%I.%I', 'public', v_child)) IS NULL THEN
        RETURN FALSE;
    END IF;

    EXECUTE format('DROP TABLE IF EXISTS %I.%I', 'public', v_child);
    RETURN TRUE;
END;
$$;

REVOKE ALL ON FUNCTION ori_ensure_monthly_partition(TEXT, INT, INT) FROM PUBLIC;
REVOKE ALL ON FUNCTION ori_ensure_monthly_partition(TEXT, INT, INT) FROM ori_tenant;

REVOKE ALL ON FUNCTION ori_drop_monthly_partition(TEXT, INT, INT) FROM PUBLIC;
REVOKE ALL ON FUNCTION ori_drop_monthly_partition(TEXT, INT, INT) FROM ori_tenant;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'ori_app') THEN
        GRANT EXECUTE ON FUNCTION ori_ensure_monthly_partition(TEXT, INT, INT) TO ori_app;
        GRANT EXECUTE ON FUNCTION ori_drop_monthly_partition(TEXT, INT, INT) TO ori_app;
    END IF;
END $$;

COMMENT ON FUNCTION ori_ensure_monthly_partition(TEXT, INT, INT) IS '受 6 张分区父表白名单约束的按月建分区助手（SECURITY DEFINER），支持 ori_app 非属主角色维护分区';
COMMENT ON FUNCTION ori_drop_monthly_partition(TEXT, INT, INT) IS '受 6 张分区父表白名单与 YYYY_MM 命名约束的按月删分区助手（SECURITY DEFINER），永不触碰 *_default';
