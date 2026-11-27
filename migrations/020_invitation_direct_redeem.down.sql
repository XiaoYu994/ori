SET lock_timeout = '3s';

DELETE FROM invitations WHERE email IS NULL;

DROP INDEX uq_invitations_pending_tenant_email;
CREATE UNIQUE INDEX uq_invitations_pending_tenant_email
    ON invitations (tenant_id, email)
    WHERE accepted_at IS NULL AND revoked_at IS NULL AND superseded_at IS NULL;

DROP INDEX idx_invitations_pending_email;
CREATE INDEX idx_invitations_pending_email
    ON invitations (email)
    WHERE accepted_at IS NULL AND revoked_at IS NULL AND superseded_at IS NULL;

ALTER TABLE invitations
    DROP CONSTRAINT ck_invitations_redeem_target,
    DROP CONSTRAINT ck_invitations_token_hash_length,
    DROP CONSTRAINT uq_invitations_token_hash,
    DROP COLUMN token_hash,
    DROP CONSTRAINT ck_invitations_email,
    ALTER COLUMN email SET NOT NULL,
    ADD CONSTRAINT ck_invitations_email CHECK (
        octet_length(email) BETWEEN 1 AND 320
        AND email = lower(email)
        AND btrim(email) = email
    );

COMMENT ON COLUMN invitations.email IS NULL;
COMMENT ON INDEX uq_invitations_pending_tenant_email IS '防止同一租户给同一邮箱重复发出待兑现邀请';
COMMENT ON INDEX idx_invitations_pending_email IS '登录回调按已验证邮箱查找待兑现邀请';
