-- 点击分析性能优化与索引调优：
-- 1. 新增租户级日维度预聚合按月范围分区表 tenant_dimension_daily（开 RLS，消除组织看板跨表大 Join）；
-- 2. 为 idx_links_tenant_expiring 补齐 expires_at 列，消除含大量未到期短链时筛选 status=expired 退化全表扫描；
-- 3. 为 idx_link_clicks_daily_tenant_day_clicks 增补 INCLUDE (bot_clicks, unique_visitors) 支持覆盖扫描。
-- 生产大表上线提示：可在执行 migrate up 前先在事务外手工运行 CONCURRENTLY 建索引步骤（见 docs/runbook.md）。
-- ddl-lint:ignore index-concurrently: partitioned parent index and short lock_timeout partial index rebuild
SET lock_timeout = '3s';

CREATE TABLE tenant_dimension_daily (
    tenant_id BIGINT NOT NULL,
    day       DATE   NOT NULL,
    dimension TEXT   NOT NULL,
    value     TEXT   NOT NULL,
    clicks    BIGINT NOT NULL,
    CONSTRAINT tenant_dimension_daily_pkey PRIMARY KEY (tenant_id, day, dimension, value),
    CONSTRAINT ck_tenant_dimension_daily_tenant_positive CHECK (tenant_id > 0),
    CONSTRAINT ck_tenant_dimension_daily_dimension
        CHECK (dimension IN ('referrer', 'device', 'client', 'country', 'os', 'browser', 'trigger')),
    CONSTRAINT ck_tenant_dimension_daily_value_length
        CHECK (octet_length(value) BETWEEN 1 AND 255),
    CONSTRAINT ck_tenant_dimension_daily_positive CHECK (clicks > 0)
) PARTITION BY RANGE (day);

DO $$
DECLARE
    base_month DATE := date_trunc('month', now() AT TIME ZONE 'UTC')::date;
    m_offset   INT;
    m_start    DATE;
    m_end      DATE;
    suffix     TEXT;
    rec        RECORD;
BEGIN
    FOR m_offset IN -3..2 LOOP
        m_start := (base_month + (m_offset || ' months')::interval)::date;
        m_end := (m_start + interval '1 month')::date;
        suffix := to_char(m_start, 'YYYY_MM');
        EXECUTE format(
            'CREATE TABLE IF NOT EXISTS %I PARTITION OF tenant_dimension_daily FOR VALUES FROM (%L) TO (%L)',
            'tenant_dimension_daily_' || suffix, m_start, m_end
        );
    END LOOP;

    FOR rec IN
        SELECT DISTINCT date_trunc('month', day)::date AS month_start
        FROM link_clicks_daily
        WHERE day >= DATE '2000-01-01' AND day < DATE '2100-01-01'
    LOOP
        m_start := rec.month_start;
        m_end := (m_start + interval '1 month')::date;
        suffix := to_char(m_start, 'YYYY_MM');
        EXECUTE format(
            'CREATE TABLE IF NOT EXISTS %I PARTITION OF tenant_dimension_daily FOR VALUES FROM (%L) TO (%L)',
            'tenant_dimension_daily_' || suffix, m_start, m_end
        );
    END LOOP;
END $$;

CREATE TABLE tenant_dimension_daily_default PARTITION OF tenant_dimension_daily DEFAULT;

INSERT INTO tenant_dimension_daily (tenant_id, day, dimension, value, clicks)
SELECT c.tenant_id, d.day, d.dimension, d.value, SUM(d.clicks)::bigint
FROM link_clicks_daily c
JOIN link_dimension_daily d
  ON d.link_id = c.link_id
 AND d.day = c.day
GROUP BY c.tenant_id, d.day, d.dimension, d.value;

GRANT SELECT ON tenant_dimension_daily TO ori_tenant;

ALTER TABLE tenant_dimension_daily ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON tenant_dimension_daily
    FOR ALL
    TO ori_tenant
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);

DROP INDEX IF EXISTS idx_links_tenant_expiring;
CREATE INDEX idx_links_tenant_expiring
    ON links (tenant_id, id DESC, expires_at)
    WHERE banned_at IS NULL AND disabled_at IS NULL AND expires_at IS NOT NULL AND deleted_at IS NULL;

DROP INDEX IF EXISTS idx_link_clicks_daily_tenant_day_clicks;
CREATE INDEX idx_link_clicks_daily_tenant_day_clicks
    ON link_clicks_daily (tenant_id, day, clicks DESC, link_id DESC)
    INCLUDE (bot_clicks, unique_visitors);

COMMENT ON TABLE tenant_dimension_daily IS '按租户与 UTC 自然日预聚合的多维点击分布（按 day 月分区，受 RLS 隔离，默认保留 90 天）';
COMMENT ON INDEX idx_links_tenant_expiring IS '按租户倒序扫描设置过期时间的短链并覆盖 expires_at 过滤';
COMMENT ON INDEX idx_link_clicks_daily_tenant_day_clicks IS '按租户与日期范围覆盖扫描点击/爬虫/UV及今日热门排序';
