-- 统一验证码挑战模型与邮箱验证码账号合并索引（ADR 0037）。
-- 1. 将 phone_otp_challenges 演进为统一的 otp_challenges (channel, target)，共用冷却/频控/锁行状态机；
-- 2. 新增 user_identities 已验证邮箱部分索引，支撑 Email OTP 首次登录时确定性关联已有账号；
-- 3. 属于平台级认证数据（无 tenant_id），不授予 shortlink_tenant 权限也不挂租户 RLS。
SET lock_timeout = '3s';

ALTER TABLE phone_otp_challenges RENAME TO otp_challenges;
ALTER TABLE otp_challenges RENAME COLUMN phone TO target;
ALTER TABLE otp_challenges RENAME CONSTRAINT ck_phone_otp_salt_len TO ck_otp_salt_len;
ALTER TABLE otp_challenges RENAME CONSTRAINT ck_phone_otp_hash_len TO ck_otp_hash_len;
ALTER TABLE otp_challenges RENAME CONSTRAINT ck_phone_otp_attempts TO ck_otp_attempts;
ALTER TABLE otp_challenges RENAME CONSTRAINT ck_phone_otp_expires_after_created TO ck_otp_expires_after_created;
ALTER TABLE otp_challenges RENAME CONSTRAINT ck_phone_otp_terminal_state TO ck_otp_terminal_state;

ALTER TABLE otp_challenges
    DROP CONSTRAINT ck_phone_otp_phone,
    ADD COLUMN channel TEXT NOT NULL DEFAULT 'phone',
    ADD CONSTRAINT ck_otp_channel CHECK (channel IN ('phone', 'email')),
    ADD CONSTRAINT ck_otp_target CHECK (
        (
            channel = 'phone'
            AND octet_length(target) BETWEEN 8 AND 16
            AND target ~ '^\+[1-9][0-9]{6,14}$'
        ) OR (
            channel = 'email'
            AND octet_length(target) BETWEEN 3 AND 320
            AND target = lower(target)
            AND btrim(target) = target
            AND position('@' IN target) > 1
        )
    );

-- 移除 DEFAULT，要求所有写入方显式声明 channel。
ALTER TABLE otp_challenges ALTER COLUMN channel DROP DEFAULT;

DROP INDEX uq_phone_otp_active_phone;
CREATE UNIQUE INDEX uq_otp_active_channel_target
    ON otp_challenges (channel, target)
    WHERE consumed_at IS NULL AND invalidated_at IS NULL;

DROP INDEX idx_phone_otp_phone_created_at;
CREATE INDEX idx_otp_channel_target_created_at
    ON otp_challenges (channel, target, created_at DESC);

ALTER INDEX idx_phone_otp_expires_at RENAME TO idx_otp_expires_at;

CREATE INDEX idx_user_identities_verified_email
    ON user_identities (email, user_id, id)
    WHERE email <> '' AND email_verified = TRUE;

COMMENT ON TABLE otp_challenges IS '手机/邮箱一次性验证码登录挑战记录（仅存随机盐与绑定通道的 HMAC-SHA256 摘要，不含 tenant_id）';
COMMENT ON COLUMN otp_challenges.channel IS '验证码通道（phone 或 email）';
COMMENT ON COLUMN otp_challenges.target IS '规范化后的目标标识（E.164 手机号或小写邮箱）';
COMMENT ON INDEX uq_otp_active_channel_target IS '保证同一通道下同一目标同时只有一条活跃验证码挑战';
COMMENT ON INDEX idx_otp_channel_target_created_at IS '支撑分通道分目标的发码冷却与小时频控窗口查询';
COMMENT ON INDEX idx_otp_expires_at IS '支撑过期验证码挑战定期分批清理';
COMMENT ON INDEX idx_user_identities_verified_email IS '支撑 Email OTP 首次登录时按已验证邮箱确定性关联既有用户账号';
