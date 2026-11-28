SET lock_timeout = '3s';

ALTER TABLE sessions
    DROP CONSTRAINT IF EXISTS ck_sessions_last_ip_length,
    DROP CONSTRAINT IF EXISTS ck_sessions_user_agent_length,
    DROP COLUMN IF EXISTS last_seen_at,
    DROP COLUMN IF EXISTS last_ip,
    DROP COLUMN IF EXISTS user_agent;
