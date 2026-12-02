-- 闭环：为短链与日点击聚合表新增去重访客数（unique_visitors）并建立按访客数游标分页部分索引。
-- ddl-lint:ignore index-concurrently: pre-allocated single migration 030 combines schema, backfill, and partial index under 3s lock_timeout
SET lock_timeout = '3s';

ALTER TABLE links
    ADD COLUMN unique_visitors BIGINT NOT NULL DEFAULT 0;

ALTER TABLE links
    ADD CONSTRAINT ck_links_unique_visitors_non_negative CHECK (unique_visitors >= 0) NOT VALID;

ALTER TABLE links VALIDATE CONSTRAINT ck_links_unique_visitors_non_negative;

-- link_clicks_daily 为按月范围分区表，PG 17 不支持对其 ADD CONSTRAINT ... NOT VALID；
-- 新列恒定 DEFAULT 0 满足 >= 0，使用列级 CHECK 原子下推至全部分区而不触发整表重写。
ALTER TABLE link_clicks_daily
    ADD COLUMN unique_visitors BIGINT NOT NULL DEFAULT 0
        CONSTRAINT ck_link_clicks_daily_unique_visitors_non_negative CHECK (unique_visitors >= 0);

WITH daily_uv AS (
    SELECT link_id, day, count(*)::bigint AS uv
    FROM link_visitors_daily
    GROUP BY link_id, day
)
UPDATE link_clicks_daily d
SET unique_visitors = u.uv
FROM daily_uv u
WHERE d.link_id = u.link_id
  AND d.day = u.day;

WITH link_uv AS (
    SELECT link_id, count(*)::bigint AS uv
    FROM link_visitors_daily
    GROUP BY link_id
)
UPDATE links l
SET unique_visitors = u.uv
FROM link_uv u
WHERE l.id = u.link_id;

CREATE INDEX IF NOT EXISTS idx_links_tenant_uv_id
    ON links (tenant_id, unique_visitors DESC, id DESC)
    WHERE deleted_at IS NULL;

COMMENT ON COLUMN links.unique_visitors IS '累计每日独立访客数之和（来自 link_visitors_daily 非爬虫去重计数）';
COMMENT ON COLUMN link_clicks_daily.unique_visitors IS '单日独立访客数（来自 link_visitors_daily 非爬虫去重计数）';
COMMENT ON INDEX idx_links_tenant_uv_id IS '管理列表按累计访客数降序游标分页部分索引';
