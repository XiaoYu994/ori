SET lock_timeout = '3s';

DROP INDEX IF EXISTS idx_tenants_deleted_at;

ALTER TABLE tenants
    DROP COLUMN IF EXISTS deleted_at;
