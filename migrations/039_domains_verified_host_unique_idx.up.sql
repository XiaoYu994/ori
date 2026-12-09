-- 仅对已完成 DNS 所有权验证的活跃域名强制全局主机名唯一，防止未验证 pending/failed 记录永久抢注主机名。
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_domains_verified_host
    ON domains (host)
    WHERE status = 'verified' AND deleted_at IS NULL;
