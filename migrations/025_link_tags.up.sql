-- 闭环 A3-2：多对多短链标签系统（tags + link_tags）（ADR 0041）。
-- 1. 新增租户级 tags 与 link_tags 表，沿用 ADR 0010 不建数据库外键，完整性与级联清理由应用层在事务内保证；
-- 2. 同租户大小写不敏感标签名唯一（uq_tags_tenant_lower_name），限定 7 色枚举与标题字节长度上限；
-- 3. 为双表授予 shortlink_tenant 读写权并开启零 OR fail-closed RLS（不加 FORCE）。
SET lock_timeout = '3s';

CREATE TABLE tags (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id  BIGINT      NOT NULL,
    name       TEXT        NOT NULL,
    color      TEXT        NOT NULL DEFAULT 'slate',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT ck_tags_tenant_positive CHECK (tenant_id > 0),
    CONSTRAINT ck_tags_name CHECK (octet_length(name) BETWEEN 1 AND 50 AND btrim(name) = name),
    CONSTRAINT ck_tags_color CHECK (color IN ('slate', 'yellow', 'mint', 'peach', 'sky', 'rose', 'violet'))
);

CREATE UNIQUE INDEX uq_tags_tenant_lower_name
    ON tags (tenant_id, lower(name));

CREATE INDEX idx_tags_tenant_id
    ON tags (tenant_id, id DESC);

CREATE TABLE link_tags (
    tenant_id  BIGINT      NOT NULL,
    link_id    BIGINT      NOT NULL,
    tag_id     BIGINT      NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (link_id, tag_id),
    CONSTRAINT ck_link_tags_tenant_positive CHECK (tenant_id > 0),
    CONSTRAINT ck_link_tags_link_positive CHECK (link_id > 0),
    CONSTRAINT ck_link_tags_tag_positive CHECK (tag_id > 0)
);

CREATE INDEX idx_link_tags_tenant_tag_link
    ON link_tags (tenant_id, tag_id, link_id DESC);

CREATE INDEX idx_link_tags_tenant_link_tag
    ON link_tags (tenant_id, link_id, tag_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON tags, link_tags TO shortlink_tenant;

ALTER TABLE tags ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON tags
    FOR ALL
    TO shortlink_tenant
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);

ALTER TABLE link_tags ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON link_tags
    FOR ALL
    TO shortlink_tenant
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);

COMMENT ON TABLE tags IS '组织（租户）维度短链标签，受 RLS 隔离，无外键（ADR 0010/0041）';
COMMENT ON COLUMN tags.color IS '标签展示色枚举：slate / yellow / mint / peach / sky / rose / violet';
COMMENT ON INDEX uq_tags_tenant_lower_name IS '同租户下标签名大小写不敏感唯一';
COMMENT ON TABLE link_tags IS '短链与标签多对多关联表，受 RLS 隔离；随 DeleteTag / PermanentDelete / CleanupTrashedLinks 事务清理';
COMMENT ON INDEX idx_link_tags_tenant_tag_link IS '按标签交集/并集筛选短链并支持倒序定位';
COMMENT ON INDEX idx_link_tags_tenant_link_tag IS '按 link_id 批量两步回填标签及删链清理关联';