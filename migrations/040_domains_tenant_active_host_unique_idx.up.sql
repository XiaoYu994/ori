-- 同租户内活跃域名保持唯一；不同租户允许并发创建待验证记录，以 DNS TXT 验证先通过者生效。
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_domains_tenant_active_host
    ON domains (tenant_id, host)
    WHERE deleted_at IS NULL;
