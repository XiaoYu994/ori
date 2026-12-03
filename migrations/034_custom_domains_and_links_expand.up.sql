-- 闭环 D1（Expand）：新增自定义品牌域名表 domains（第 17 张 RLS 隔离表），
-- 并为 links 增量扩充可空 domain_id 与放宽自定义短码格式约束（NOT VALID，不阻塞在途读写）。
SET lock_timeout = '3s';

CREATE TABLE domains (
    id                 BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id          BIGINT      NOT NULL,
    host               TEXT        NOT NULL,
    status             TEXT        NOT NULL DEFAULT 'pending',
    verification_token TEXT        NOT NULL,
    last_error         TEXT        NOT NULL DEFAULT '',
    verified_at        TIMESTAMPTZ,
    last_checked_at    TIMESTAMPTZ,
    created_by         BIGINT,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at         TIMESTAMPTZ,
    CONSTRAINT ck_domains_tenant_positive CHECK (tenant_id > 0),
    CONSTRAINT ck_domains_host_format CHECK (
        octet_length(host) BETWEEN 4 AND 253
        AND host = lower(host)
        AND host ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$'
    ),
    CONSTRAINT ck_domains_status CHECK (status IN ('pending', 'verified', 'failed')),
    CONSTRAINT ck_domains_token_length CHECK (octet_length(verification_token) BETWEEN 16 AND 128),
    CONSTRAINT ck_domains_last_error_length CHECK (octet_length(last_error) <= 512),
    CONSTRAINT ck_domains_created_by_positive CHECK (created_by IS NULL OR created_by > 0)
);

CREATE UNIQUE INDEX uq_domains_active_host
    ON domains (host)
    WHERE deleted_at IS NULL;

CREATE INDEX idx_domains_tenant_id
    ON domains (tenant_id, id DESC)
    WHERE deleted_at IS NULL;

GRANT SELECT, INSERT, UPDATE, DELETE ON domains TO ori_tenant;

ALTER TABLE domains ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON domains
    FOR ALL
    TO ori_tenant
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);

ALTER TABLE links
    ADD COLUMN domain_id BIGINT;

ALTER TABLE links
    ADD CONSTRAINT ck_links_domain_id_positive CHECK (domain_id IS NULL OR domain_id > 0) NOT VALID;

ALTER TABLE links
    ADD CONSTRAINT ck_links_code_slug_format CHECK (code ~ '^[0-9A-Za-z][0-9A-Za-z_-]{1,62}[0-9A-Za-z]$') NOT VALID;

COMMENT ON TABLE domains IS '租户自定义品牌域名表（受 RLS 隔离，软删释放活跃主机名占坑）';
COMMENT ON COLUMN domains.host IS '规范化小写域名（无端口与尾点）';
COMMENT ON COLUMN domains.status IS 'DNS 所有权验证状态：pending/verified/failed';
COMMENT ON COLUMN domains.verification_token IS 'DNS TXT 记录校验令牌（ori-verify=...）';
COMMENT ON COLUMN links.domain_id IS '可选自定义域名 ID；NULL 表示平台默认短链域';
COMMENT ON INDEX uq_domains_active_host IS '全局唯一活跃域名索引，软删后允许同域名重新绑定';
COMMENT ON INDEX idx_domains_tenant_id IS '按租户倒序分页扫描活跃自定义域名';
