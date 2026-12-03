-- 闭环 D1（Expand）：事务外在线并发创建按自定义域名筛选活跃短链的部分索引（严格单文件单语句）。
CREATE INDEX CONCURRENTLY idx_links_tenant_domain_id ON links (tenant_id, domain_id, id DESC) WHERE domain_id IS NOT NULL AND deleted_at IS NULL;
