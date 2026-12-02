SET lock_timeout = '3s';

ALTER TABLE tenants
    ADD COLUMN deleted_at TIMESTAMPTZ;

-- ddl-lint:ignore index-concurrently: partial index on newly added all-NULL deleted_at column within single migration 031
CREATE INDEX idx_tenants_deleted_at
    ON tenants (deleted_at, id)
    WHERE deleted_at IS NOT NULL;

COMMENT ON COLUMN tenants.deleted_at IS '组织软删除时间；非空表示组织已解散，禁止鉴权、邀请与新写入';
COMMENT ON INDEX idx_tenants_deleted_at IS '供后台任务定位并清理已软删除组织的残留数据';
