SET lock_timeout = '3s';

DROP FUNCTION IF EXISTS ori_search_audit_log_ids(TIMESTAMPTZ, TIMESTAMPTZ, JSONB, INT);
DROP FUNCTION IF EXISTS ori_search_link_ids(TEXT, BOOLEAN, INT);

DROP INDEX IF EXISTS idx_audit_logs_metadata_gin;
DROP INDEX IF EXISTS idx_audit_logs_tenant_request_id;
DROP INDEX IF EXISTS idx_audit_logs_tenant_target_created_id;
DROP INDEX IF EXISTS idx_audit_logs_tenant_action_created_id;
DROP INDEX IF EXISTS idx_audit_logs_tenant_created_id;

CREATE INDEX IF NOT EXISTS idx_audit_logs_tenant_id ON audit_logs (tenant_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_audit_logs_tenant_action_id ON audit_logs (tenant_id, action, id DESC);

-- 必须先删除依赖 gin_trgm_ops 的索引，再卸载 pg_trgm 扩展。
DROP INDEX IF EXISTS idx_links_search_trgm;
DROP EXTENSION IF EXISTS pg_trgm;
