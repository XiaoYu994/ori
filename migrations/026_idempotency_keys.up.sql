SET lock_timeout = '3s';

CREATE TABLE idempotency_keys (
    id               BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    scope_kind       TEXT NOT NULL,
    scope_id         BIGINT NOT NULL,
    tenant_id        BIGINT,
    method_route     TEXT NOT NULL,
    key_hash         BYTEA NOT NULL,
    request_hash     BYTEA NOT NULL,
    status           TEXT NOT NULL,
    response_status  INTEGER,
    response_headers JSONB,
    response_body    BYTEA,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at       TIMESTAMPTZ NOT NULL,

    CONSTRAINT ck_idempotency_scope CHECK (
        (scope_kind = 'tenant' AND tenant_id IS NOT NULL AND tenant_id = scope_id AND scope_id > 0)
        OR
        (scope_kind = 'user' AND tenant_id IS NULL AND scope_id > 0)
    ),
    CONSTRAINT ck_idempotency_hashes CHECK (
        octet_length(key_hash) = 32 AND octet_length(request_hash) = 32
    ),
    CONSTRAINT ck_idempotency_method_route CHECK (
        char_length(method_route) BETWEEN 1 AND 128
    ),
    CONSTRAINT ck_idempotency_status CHECK (
        status IN ('in_progress', 'completed')
    ),
    CONSTRAINT ck_idempotency_completed_fields CHECK (
        (status = 'in_progress' AND response_status IS NULL AND response_headers IS NULL AND response_body IS NULL)
        OR
        (status = 'completed' AND response_status BETWEEN 200 AND 299 AND response_headers IS NOT NULL AND response_body IS NOT NULL)
    ),
    CONSTRAINT ck_idempotency_expires_after_created CHECK (
        expires_at > created_at
    )
);

CREATE UNIQUE INDEX uq_idempotency_keys_scope_route_key
    ON idempotency_keys (scope_kind, scope_id, method_route, key_hash);

CREATE INDEX idx_idempotency_keys_expires_at
    ON idempotency_keys (expires_at);

GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE idempotency_keys TO ori_tenant;

ALTER TABLE idempotency_keys ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON idempotency_keys
    TO ori_tenant
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);
