-- 闭环 C3：CSV 批量导入短链异步任务与行级失败明细表。
-- 1. 新增 import_jobs 与 import_job_errors，沿用无数据库外键设计，由应用层事务及 worker 周期清理维护一致性；
-- 2. 为两表授予 ori_tenant 受限权限并开启零 OR 分支 fail-closed RLS（不加 FORCE）；
-- 3. 活跃/终态部分索引分别服务卡死超时恢复、终态保留期清理与租户分页查询。
SET lock_timeout = '3s';

CREATE TABLE import_jobs (
    id                 BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id          BIGINT      NOT NULL,
    created_by         BIGINT,
    actor_kind         TEXT        NOT NULL,
    actor_id           BIGINT,
    request_id         TEXT        NOT NULL DEFAULT '',
    filename           TEXT        NOT NULL DEFAULT '',
    status             TEXT        NOT NULL DEFAULT 'pending',
    total_rows         INTEGER     NOT NULL DEFAULT 0,
    processed_rows     INTEGER     NOT NULL DEFAULT 0,
    succeeded_rows     INTEGER     NOT NULL DEFAULT 0,
    failed_rows        INTEGER     NOT NULL DEFAULT 0,
    last_processed_row INTEGER     NOT NULL DEFAULT 0,
    source_csv         BYTEA,
    error_message      TEXT        NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at         TIMESTAMPTZ,
    finished_at        TIMESTAMPTZ,
    CONSTRAINT ck_import_jobs_tenant_positive CHECK (tenant_id > 0),
    CONSTRAINT ck_import_jobs_created_by_positive CHECK (created_by IS NULL OR created_by > 0),
    CONSTRAINT ck_import_jobs_actor CHECK (
        (actor_kind IN ('user', 'api_key') AND actor_id IS NOT NULL AND actor_id > 0)
        OR (actor_kind IN ('operator', 'system') AND actor_id IS NULL)
    ),
    CONSTRAINT ck_import_jobs_request_id_len CHECK (octet_length(request_id) <= 128),
    CONSTRAINT ck_import_jobs_filename_len CHECK (octet_length(filename) <= 255),
    CONSTRAINT ck_import_jobs_status CHECK (status IN ('pending', 'running', 'completed', 'failed')),
    CONSTRAINT ck_import_jobs_counts CHECK (
        total_rows >= 0
        AND processed_rows >= 0
        AND succeeded_rows >= 0
        AND failed_rows >= 0
        AND last_processed_row >= 0
        AND processed_rows = succeeded_rows + failed_rows
        AND processed_rows <= total_rows
    ),
    CONSTRAINT ck_import_jobs_error_len CHECK (octet_length(error_message) <= 1024),
    CONSTRAINT ck_import_jobs_terminal_fields CHECK (
        (status IN ('pending', 'running') AND finished_at IS NULL)
        OR (status IN ('completed', 'failed') AND finished_at IS NOT NULL AND source_csv IS NULL)
    )
);

CREATE INDEX idx_import_jobs_tenant_id
    ON import_jobs (tenant_id, id DESC);

CREATE INDEX idx_import_jobs_active_updated
    ON import_jobs (updated_at, id)
    WHERE status IN ('pending', 'running');

CREATE INDEX idx_import_jobs_finished_at
    ON import_jobs (finished_at, id)
    WHERE finished_at IS NOT NULL;

CREATE TABLE import_job_errors (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id     BIGINT      NOT NULL,
    import_job_id BIGINT      NOT NULL,
    row_number    INTEGER     NOT NULL,
    raw_url       TEXT        NOT NULL DEFAULT '',
    raw_title     TEXT        NOT NULL DEFAULT '',
    raw_expires   TEXT        NOT NULL DEFAULT '',
    raw_tags      TEXT        NOT NULL DEFAULT '',
    error_code    TEXT        NOT NULL,
    error_message TEXT        NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT ck_import_job_errors_tenant_positive CHECK (tenant_id > 0),
    CONSTRAINT ck_import_job_errors_job_positive CHECK (import_job_id > 0),
    CONSTRAINT ck_import_job_errors_row_positive CHECK (row_number > 0),
    CONSTRAINT ck_import_job_errors_code CHECK (octet_length(error_code) BETWEEN 1 AND 64),
    CONSTRAINT ck_import_job_errors_message CHECK (octet_length(error_message) BETWEEN 1 AND 512)
);

CREATE UNIQUE INDEX uq_import_job_errors_job_row
    ON import_job_errors (import_job_id, row_number);

CREATE INDEX idx_import_job_errors_tenant_job_row
    ON import_job_errors (tenant_id, import_job_id, row_number ASC);

GRANT SELECT, INSERT, UPDATE ON import_jobs TO ori_tenant;
GRANT SELECT, INSERT ON import_job_errors TO ori_tenant;

ALTER TABLE import_jobs ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON import_jobs
    FOR ALL
    TO ori_tenant
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);

ALTER TABLE import_job_errors ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON import_job_errors
    FOR ALL
    TO ori_tenant
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);

COMMENT ON TABLE import_jobs IS '租户 CSV 批量导入短链异步任务主表，受 RLS 隔离；终态清空 source_csv';
COMMENT ON INDEX idx_import_jobs_active_updated IS '供 worker 定期扫描超时卡死的活跃导入任务并标记失败';
COMMENT ON INDEX idx_import_jobs_finished_at IS '供 worker 按保留期分批清理已终态导入任务';
COMMENT ON TABLE import_job_errors IS 'CSV 批量导入行级失败明细，支持分批分页查看与流式导出修正 CSV，受 RLS 隔离';
COMMENT ON INDEX uq_import_job_errors_job_row IS '保障任务重试或续跑时同任务同行号错误落库幂等不重复';
COMMENT ON INDEX idx_import_job_errors_tenant_job_row IS '按行号升序 Keyset 分页查询与流式导出失败行';
