SET lock_timeout = '3s';

DROP INDEX IF EXISTS idx_link_clicks_daily_tenant_day_clicks;
CREATE INDEX idx_link_clicks_daily_tenant_day_clicks
    ON link_clicks_daily (tenant_id, day, clicks DESC, link_id DESC);

DROP INDEX IF EXISTS idx_links_tenant_expiring;
CREATE INDEX idx_links_tenant_expiring
    ON links (tenant_id, id DESC)
    WHERE banned_at IS NULL AND disabled_at IS NULL AND expires_at IS NOT NULL AND deleted_at IS NULL;

DROP TABLE IF EXISTS tenant_dimension_daily;
