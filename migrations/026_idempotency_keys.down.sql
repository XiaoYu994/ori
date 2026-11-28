SET lock_timeout = '3s';

DROP POLICY IF EXISTS tenant_isolation ON idempotency_keys;
ALTER TABLE idempotency_keys DISABLE ROW LEVEL SECURITY;
DROP TABLE IF EXISTS idempotency_keys;
