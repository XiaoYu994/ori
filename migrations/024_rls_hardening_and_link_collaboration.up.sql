-- 闭环 A3-1：RLS 全覆盖兜底（tenants / link_clicks_daily）+ 短链协作与软删回收站（ADR 0040）。
-- 1. 为 tenants 与 link_clicks_daily 开启引擎级 RLS（不加 FORCE，保持跨租户白名单路径畅通）；
-- 2. links 新增 title、created_by、version、deleted_at，约束 banned_at 与 deleted_at 严格互斥；
-- 3. 重建 links 活跃部分索引排除软删行，并新增回收站展示索引与 worker 分批物理清理索引。
SET lock_timeout = '3s';

ALTER TABLE tenants ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON tenants
    FOR ALL
    TO shortlink_tenant
    USING (id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);

ALTER TABLE link_clicks_daily ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON link_clicks_daily
    FOR ALL
    TO shortlink_tenant
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);

ALTER TABLE links
    ADD COLUMN title      TEXT NOT NULL DEFAULT '',
    ADD COLUMN created_by BIGINT,
    ADD COLUMN version    INT  NOT NULL DEFAULT 1,
    ADD COLUMN deleted_at TIMESTAMPTZ,
    ADD CONSTRAINT ck_links_title_length CHECK (octet_length(title) <= 200 AND btrim(title) = title),
    ADD CONSTRAINT ck_links_created_by_positive CHECK (created_by IS NULL OR created_by > 0),
    ADD CONSTRAINT ck_links_version_positive CHECK (version >= 1),
    ADD CONSTRAINT ck_links_not_both_banned_and_deleted CHECK (NOT (banned_at IS NOT NULL AND deleted_at IS NOT NULL));

DROP INDEX idx_links_tenant_id;
DROP INDEX idx_links_tenant_clicks;
DROP INDEX idx_links_tenant_banned;
DROP INDEX idx_links_tenant_disabled;
DROP INDEX idx_links_tenant_expiring;

CREATE INDEX idx_links_tenant_id
    ON links (tenant_id, id)
    WHERE deleted_at IS NULL;

CREATE INDEX idx_links_tenant_clicks
    ON links (tenant_id, clicks DESC, id DESC)
    WHERE deleted_at IS NULL;

CREATE INDEX idx_links_tenant_banned
    ON links (tenant_id, id DESC)
    WHERE banned_at IS NOT NULL AND deleted_at IS NULL;

CREATE INDEX idx_links_tenant_disabled
    ON links (tenant_id, id DESC)
    WHERE banned_at IS NULL AND disabled_at IS NOT NULL AND deleted_at IS NULL;

CREATE INDEX idx_links_tenant_expiring
    ON links (tenant_id, id DESC)
    WHERE banned_at IS NULL AND disabled_at IS NULL AND expires_at IS NOT NULL AND deleted_at IS NULL;

CREATE INDEX idx_links_tenant_deleted
    ON links (tenant_id, deleted_at DESC, id DESC)
    WHERE deleted_at IS NOT NULL;

CREATE INDEX idx_links_deleted_at
    ON links (deleted_at)
    WHERE deleted_at IS NOT NULL;

COMMENT ON COLUMN links.title IS '短链团队协作标题或备注（可选，最长 200 UTF-8 字节）';
COMMENT ON COLUMN links.created_by IS '由浏览器会话用户创建时的创建者 users.id；API Key 创建时为空（无外键，ADR 0010）';
COMMENT ON COLUMN links.version IS '乐观锁版本号，每次编辑、恢复、封禁或解封单调递增';
COMMENT ON COLUMN links.deleted_at IS '移入回收站时间；非空表示在回收站中等待 30 天保留期物理清理，且严禁与 banned_at 共存';
COMMENT ON INDEX idx_links_tenant_deleted IS '按租户倒序扫描回收站列表';
COMMENT ON INDEX idx_links_deleted_at IS '供 console worker 按保留期分批物理清理过期回收站短链';
