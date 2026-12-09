-- 收缩淘汰旧的全局活跃域名唯一索引（已由 uq_domains_verified_host 与 uq_domains_tenant_active_host 取代）。
DROP INDEX CONCURRENTLY IF EXISTS uq_domains_active_host;
