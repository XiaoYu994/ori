SET lock_timeout = '3s';

DROP INDEX IF EXISTS idx_links_deleted_at;
DROP INDEX IF EXISTS idx_links_tenant_deleted;
DROP INDEX IF EXISTS idx_links_tenant_expiring;
DROP INDEX IF EXISTS idx_links_tenant_disabled;
DROP INDEX IF EXISTS idx_links_tenant_banned;
DROP INDEX IF EXISTS idx_links_tenant_clicks;
DROP INDEX IF EXISTS idx_links_tenant_id;

CREATE INDEX idx_links_tenant_id ON links (tenant_id, id);
CREATE INDEX idx_links_tenant_clicks ON links (tenant_id, clicks DESC, id DESC);
CREATE INDEX idx_links_tenant_banned
    ON links (tenant_id, id DESC)
    WHERE banned_at IS NOT NULL;
CREATE INDEX idx_links_tenant_disabled
    ON links (tenant_id, id DESC)
    WHERE banned_at IS NULL AND disabled_at IS NOT NULL;
CREATE INDEX idx_links_tenant_expiring
    ON links (tenant_id, id DESC)
    WHERE banned_at IS NULL AND disabled_at IS NULL AND expires_at IS NOT NULL;

ALTER TABLE links
    DROP CONSTRAINT IF EXISTS ck_links_not_both_banned_and_deleted,
    DROP CONSTRAINT IF EXISTS ck_links_version_positive,
    DROP CONSTRAINT IF EXISTS ck_links_created_by_positive,
    DROP CONSTRAINT IF EXISTS ck_links_title_length,
    DROP COLUMN IF EXISTS deleted_at,
    DROP COLUMN IF EXISTS version,
    DROP COLUMN IF EXISTS created_by,
    DROP COLUMN IF EXISTS title;

DROP POLICY IF EXISTS tenant_isolation ON link_clicks_daily;
ALTER TABLE link_clicks_daily DISABLE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS tenant_isolation ON tenants;
ALTER TABLE tenants DISABLE ROW LEVEL SECURITY;
