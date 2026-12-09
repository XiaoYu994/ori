CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_domains_active_host
    ON domains (host)
    WHERE deleted_at IS NULL;
