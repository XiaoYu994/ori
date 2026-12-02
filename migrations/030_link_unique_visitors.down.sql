SET lock_timeout = '3s';

DROP INDEX IF EXISTS idx_links_tenant_uv_id;

ALTER TABLE link_clicks_daily
    DROP CONSTRAINT IF EXISTS ck_link_clicks_daily_unique_visitors_non_negative,
    DROP COLUMN IF EXISTS unique_visitors;

ALTER TABLE links
    DROP CONSTRAINT IF EXISTS ck_links_unique_visitors_non_negative,
    DROP COLUMN IF EXISTS unique_visitors;
