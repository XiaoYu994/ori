-- 闭环 A1：全登录方式通用的邀请链接直兑（ADR 0036）。
-- 1. 允许 invitations.email 为空，支撑手机号 OTP 用户与不限邮箱的直兑链接邀请；
-- 2. 新增 token_hash（SHA-256 32 字节）及唯一约束，明文 orii_ 令牌绝不存主表；
-- 3. 调整两张待兑现部分索引显式过滤 email IS NOT NULL，隔离无邮箱链接并保持零 OR。
SET lock_timeout = '3s';

ALTER TABLE invitations
    ALTER COLUMN email DROP NOT NULL,
    DROP CONSTRAINT ck_invitations_email,
    ADD CONSTRAINT ck_invitations_email CHECK (
        email IS NULL OR (
            octet_length(email) BETWEEN 1 AND 320
            AND email = lower(email)
            AND btrim(email) = email
        )
    ),
    ADD COLUMN token_hash BYTEA,
    ADD CONSTRAINT uq_invitations_token_hash UNIQUE (token_hash),
    ADD CONSTRAINT ck_invitations_token_hash_length CHECK (
        token_hash IS NULL OR octet_length(token_hash) = 32
    ),
    ADD CONSTRAINT ck_invitations_redeem_target CHECK (
        email IS NOT NULL OR token_hash IS NOT NULL
    );

DROP INDEX uq_invitations_pending_tenant_email;
CREATE UNIQUE INDEX uq_invitations_pending_tenant_email
    ON invitations (tenant_id, email)
    WHERE email IS NOT NULL AND accepted_at IS NULL AND revoked_at IS NULL AND superseded_at IS NULL;

DROP INDEX idx_invitations_pending_email;
CREATE INDEX idx_invitations_pending_email
    ON invitations (email)
    WHERE email IS NOT NULL AND accepted_at IS NULL AND revoked_at IS NULL AND superseded_at IS NULL;

COMMENT ON COLUMN invitations.email IS '受邀人小写邮箱；为空表示不限邮箱的直兑邀请链接';
COMMENT ON COLUMN invitations.token_hash IS '直兑邀请一次性令牌（orii_ 前缀）的 32 字节 SHA-256 摘要，供 /invitations/preview 与 /accept 点查';
COMMENT ON INDEX uq_invitations_pending_tenant_email IS '防止同一租户给同一指定邮箱重复发出待兑现邀请；无邮箱直兑链接不受此限制';
COMMENT ON INDEX idx_invitations_pending_email IS '登录回调按已验证邮箱查找待兑现指定邮箱邀请（忽略无邮箱直兑链接）';
