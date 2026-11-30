-- 阶段 29：为 jobs 表启用非 FORCE RLS，防止 ori_tenant 角色跨租户写/读任务（表属主与后台 worker 不受影响）。
SET lock_timeout = '3s';

ALTER TABLE jobs ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON jobs
    FOR ALL
    TO ori_tenant
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);
