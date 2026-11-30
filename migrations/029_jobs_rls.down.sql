SET lock_timeout = '3s';

DROP POLICY IF EXISTS tenant_isolation ON jobs;
ALTER TABLE jobs DISABLE ROW LEVEL SECURITY;
