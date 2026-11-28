-- 闭环 B2：短链 pg_trgm GIN 模糊搜索索引 + 审计日志分区裁剪与目标/请求/JSONB 索引（ADR 0044）。
-- 生产大表零停机上线路径：在执行 migrate up 前，先在事务外手工运行
--   CREATE EXTENSION IF NOT EXISTS pg_trgm;
--   CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_links_search_trgm ON links USING gin ((code || ' ' || url || ' ' || title) gin_trgm_ops);
-- 对分区表 audit_logs 可按 PG 文档逐分区 CONCURRENTLY 建索引后 ATTACH PARTITION；
-- 随后执行本迁移时 IF NOT EXISTS 将秒级跳过，无长锁阻塞（详见 docs/runbook.md）。
SET lock_timeout = '3s';

CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- 短链三列组合模糊检索 GIN 索引（同时加速活跃列表与回收站搜索；不覆盖 clicks 列以保留 HOT Update 潜力）。
CREATE INDEX IF NOT EXISTS idx_links_search_trgm
    ON links USING gin ((code || ' ' || url || ' ' || title) gin_trgm_ops);

-- 替换仅按 id DESC 的旧审计索引，全面对齐 (created_at DESC, id DESC) 以配合月分区裁剪与复合游标零排序扫描。
DROP INDEX IF EXISTS idx_audit_logs_tenant_id;
DROP INDEX IF EXISTS idx_audit_logs_tenant_action_id;

CREATE INDEX IF NOT EXISTS idx_audit_logs_tenant_created_id
    ON audit_logs (tenant_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_audit_logs_tenant_action_created_id
    ON audit_logs (tenant_id, action, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_audit_logs_tenant_target_created_id
    ON audit_logs (tenant_id, target_type, target_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_audit_logs_tenant_request_id
    ON audit_logs (tenant_id, request_id, created_at DESC, id DESC)
    WHERE request_id <> '';

CREATE INDEX IF NOT EXISTS idx_audit_logs_metadata_gin
    ON audit_logs USING gin (metadata jsonb_path_ops);

COMMENT ON INDEX idx_links_search_trgm IS '短链 code/url/title 组合三元组 GIN 索引，支撑任意子串与中文模糊搜索';
COMMENT ON INDEX idx_audit_logs_tenant_created_id IS '按租户与时间窗倒序复合游标分页主索引（对齐 created_at 月分区键）';
COMMENT ON INDEX idx_audit_logs_tenant_action_created_id IS '按租户+动作+时间窗倒序复合游标分页索引';
COMMENT ON INDEX idx_audit_logs_tenant_target_created_id IS '按租户+目标对象(target_type, target_id)+时间窗倒序追溯索引';
COMMENT ON INDEX idx_audit_logs_tenant_request_id IS '按租户+非空请求编号/任务编号倒序追溯部分索引';
COMMENT ON INDEX idx_audit_logs_metadata_gin IS '审计元数据 jsonb_path_ops GIN 索引，支撑受控键值 @> 精确检索';

-- PostgreSQL RLS 策略对非 LEAKPROOF 操作符（|| / ~~* / @>）会阻止 ori_tenant 会话直连 GIN 索引；
-- 提供只读、无 tenant_id 入参且对未设置 app.tenant_id 默认拒绝的窄候选 ID 探针函数，
-- 由外层 ori_tenant RLS 事务按主键/分区键二次回表并继续执行权限与全部筛选条件。
CREATE OR REPLACE FUNCTION ori_search_link_ids(
    p_pattern TEXT,
    p_trashed BOOLEAN,
    p_limit INT
) RETURNS TABLE (id BIGINT)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = public, pg_temp
AS $$
DECLARE
    v_tenant_id BIGINT;
    v_limit INT;
BEGIN
    v_tenant_id := NULLIF(current_setting('app.tenant_id', true), '')::bigint;
    IF v_tenant_id IS NULL OR v_tenant_id <= 0 OR p_pattern IS NULL OR p_pattern = '' THEN
        RETURN;
    END IF;
    v_limit := LEAST(GREATEST(COALESCE(p_limit, 0), 1), 1001);

    IF p_trashed THEN
        RETURN QUERY
        SELECT l.id
        FROM links l
        WHERE l.tenant_id = v_tenant_id
          AND l.deleted_at IS NOT NULL
          AND (l.code || ' ' || l.url || ' ' || l.title) ILIKE p_pattern
          AND (l.code ILIKE p_pattern OR l.url ILIKE p_pattern OR l.title ILIKE p_pattern)
        ORDER BY l.id DESC
        LIMIT v_limit;
    ELSE
        RETURN QUERY
        SELECT l.id
        FROM links l
        WHERE l.tenant_id = v_tenant_id
          AND l.deleted_at IS NULL
          AND (l.code || ' ' || l.url || ' ' || l.title) ILIKE p_pattern
          AND (l.code ILIKE p_pattern OR l.url ILIKE p_pattern OR l.title ILIKE p_pattern)
        ORDER BY l.id DESC
        LIMIT v_limit;
    END IF;
END;
$$;

CREATE OR REPLACE FUNCTION ori_search_audit_log_ids(
    p_from TIMESTAMPTZ,
    p_to TIMESTAMPTZ,
    p_meta JSONB,
    p_limit INT
) RETURNS TABLE (id BIGINT, created_at TIMESTAMPTZ)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = public, pg_temp
AS $$
DECLARE
    v_tenant_id BIGINT;
    v_limit INT;
BEGIN
    v_tenant_id := NULLIF(current_setting('app.tenant_id', true), '')::bigint;
    IF v_tenant_id IS NULL OR v_tenant_id <= 0 OR p_meta IS NULL OR p_meta = '{}'::jsonb THEN
        RETURN;
    END IF;
    v_limit := LEAST(GREATEST(COALESCE(p_limit, 0), 1), 1001);

    IF p_from IS NOT NULL AND p_to IS NOT NULL THEN
        RETURN QUERY
        SELECT a.id, a.created_at
        FROM audit_logs a
        WHERE a.tenant_id = v_tenant_id
          AND a.created_at >= p_from
          AND a.created_at <= p_to
          AND a.metadata @> p_meta
        ORDER BY a.created_at DESC, a.id DESC
        LIMIT v_limit;
    ELSIF p_from IS NOT NULL THEN
        RETURN QUERY
        SELECT a.id, a.created_at
        FROM audit_logs a
        WHERE a.tenant_id = v_tenant_id
          AND a.created_at >= p_from
          AND a.metadata @> p_meta
        ORDER BY a.created_at DESC, a.id DESC
        LIMIT v_limit;
    ELSIF p_to IS NOT NULL THEN
        RETURN QUERY
        SELECT a.id, a.created_at
        FROM audit_logs a
        WHERE a.tenant_id = v_tenant_id
          AND a.created_at <= p_to
          AND a.metadata @> p_meta
        ORDER BY a.created_at DESC, a.id DESC
        LIMIT v_limit;
    ELSE
        RETURN QUERY
        SELECT a.id, a.created_at
        FROM audit_logs a
        WHERE a.tenant_id = v_tenant_id
          AND a.metadata @> p_meta
        ORDER BY a.created_at DESC, a.id DESC
        LIMIT v_limit;
    END IF;
END;
$$;

REVOKE ALL ON FUNCTION ori_search_link_ids(TEXT, BOOLEAN, INT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ori_search_link_ids(TEXT, BOOLEAN, INT) TO ori_tenant;

REVOKE ALL ON FUNCTION ori_search_audit_log_ids(TIMESTAMPTZ, TIMESTAMPTZ, JSONB, INT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ori_search_audit_log_ids(TIMESTAMPTZ, TIMESTAMPTZ, JSONB, INT) TO ori_tenant;

COMMENT ON FUNCTION ori_search_link_ids(TEXT, BOOLEAN, INT) IS '只读短链模糊检索候选 ID 探针：严格读取 app.tenant_id，解决 ori_tenant RLS 阻止非 LEAKPROOF GIN 操作符下推问题';
COMMENT ON FUNCTION ori_search_audit_log_ids(TIMESTAMPTZ, TIMESTAMPTZ, JSONB, INT) IS '只读审计 JSONB 检索候选 (id, created_at) 探针：严格读取 app.tenant_id 并按时间窗裁剪月分区';
