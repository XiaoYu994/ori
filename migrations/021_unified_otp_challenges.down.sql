SET lock_timeout = '3s';

DROP INDEX idx_user_identities_verified_email;

DELETE FROM otp_challenges WHERE channel <> 'phone';

DROP INDEX uq_otp_active_channel_target;
DROP INDEX idx_otp_channel_target_created_at;
ALTER INDEX idx_otp_expires_at RENAME TO idx_phone_otp_expires_at;

ALTER TABLE otp_challenges
    DROP CONSTRAINT ck_otp_target,
    DROP CONSTRAINT ck_otp_channel,
    DROP COLUMN channel;

ALTER TABLE otp_challenges RENAME COLUMN target TO phone;
ALTER TABLE otp_challenges RENAME CONSTRAINT ck_otp_salt_len TO ck_phone_otp_salt_len;
ALTER TABLE otp_challenges RENAME CONSTRAINT ck_otp_hash_len TO ck_phone_otp_hash_len;
ALTER TABLE otp_challenges RENAME CONSTRAINT ck_otp_attempts TO ck_phone_otp_attempts;
ALTER TABLE otp_challenges RENAME CONSTRAINT ck_otp_expires_after_created TO ck_phone_otp_expires_after_created;
ALTER TABLE otp_challenges RENAME CONSTRAINT ck_otp_terminal_state TO ck_phone_otp_terminal_state;

ALTER TABLE otp_challenges
    ADD CONSTRAINT ck_phone_otp_phone CHECK (
        octet_length(phone) BETWEEN 8 AND 16
        AND phone ~ '^\+[1-9][0-9]{6,14}$'
    );

ALTER TABLE otp_challenges RENAME TO phone_otp_challenges;

CREATE UNIQUE INDEX uq_phone_otp_active_phone
    ON phone_otp_challenges (phone)
    WHERE consumed_at IS NULL AND invalidated_at IS NULL;

CREATE INDEX idx_phone_otp_phone_created_at
    ON phone_otp_challenges (phone, created_at DESC);

COMMENT ON TABLE phone_otp_challenges IS '手机号短信验证码登录挑战记录（仅存随机盐与 HMAC-SHA256 摘要，不含 tenant_id）';
COMMENT ON INDEX uq_phone_otp_active_phone IS '保证同一手机号同时只有一条活跃验证码挑战';
COMMENT ON INDEX idx_phone_otp_phone_created_at IS '支撑发码冷却与小时频控窗口查询';
COMMENT ON INDEX idx_phone_otp_expires_at IS '支撑过期验证码挑战定期分批清理';
