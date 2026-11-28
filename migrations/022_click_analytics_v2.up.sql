-- 点击分析详情升级（ADR 0038）：
-- 1. links 新增可空 last_clicked_at，严禁建索引以保护 HOT Update；
-- 2. link_clicks_daily 新增 bot_clicks 独立计数列并约束 0 <= bot_clicks <= clicks；
-- 3. link_dimension_daily 扩展 dimension CHECK 约束以承载 country/os/browser/trigger（保留 'client' 兼容存量行与滚动窗口）；
-- 4. 新建按 hour TIMESTAMPTZ 月范围分区表 link_clicks_hourly 及 _default 兜底分区，授予 shortlink_tenant 只读权限。
SET lock_timeout = '3s';

ALTER TABLE links
    ADD COLUMN last_clicked_at TIMESTAMPTZ;

COMMENT ON COLUMN links.last_clicked_at IS '最近一次点击时间（UTC，只作展示与运维治理，严禁建索引以保护 HOT Update）';

ALTER TABLE link_clicks_daily
    ADD COLUMN bot_clicks BIGINT NOT NULL DEFAULT 0,
    ADD CONSTRAINT ck_link_clicks_daily_bot_bounds CHECK (bot_clicks >= 0 AND bot_clicks <= clicks);

COMMENT ON COLUMN link_clicks_daily.bot_clicks IS '当天点击总数中属于机器人/预览抓取器的点击数';

ALTER TABLE link_dimension_daily
    DROP CONSTRAINT ck_link_dimension_daily_dimension,
    ADD CONSTRAINT ck_link_dimension_daily_dimension
        CHECK (dimension IN ('referrer', 'device', 'client', 'country', 'os', 'browser', 'trigger'));

COMMENT ON TABLE link_dimension_daily IS '按天、按维度的点击聚合，dimension 为 referrer、device、country、os、browser、trigger（含历史 client）（按 day 月分区）';

CREATE TABLE link_clicks_hourly (
    link_id    BIGINT      NOT NULL,
    hour       TIMESTAMPTZ NOT NULL,
    clicks     BIGINT      NOT NULL,
    bot_clicks BIGINT      NOT NULL DEFAULT 0,
    CONSTRAINT link_clicks_hourly_pkey PRIMARY KEY (link_id, hour),
    CONSTRAINT ck_link_clicks_hourly_utc_hour CHECK (hour = date_trunc('hour', hour, 'UTC')),
    CONSTRAINT ck_link_clicks_hourly_positive CHECK (clicks > 0),
    CONSTRAINT ck_link_clicks_hourly_bot_bounds CHECK (bot_clicks >= 0 AND bot_clicks <= clicks)
) PARTITION BY RANGE (hour);

DO $$
DECLARE
    base_month DATE := date_trunc('month', now() AT TIME ZONE 'UTC')::date;
    m_offset   INT;
    m_start    DATE;
    m_end      DATE;
    suffix     TEXT;
    ts_start   TEXT;
    ts_end     TEXT;
BEGIN
    FOR m_offset IN -1..2 LOOP
        m_start := (base_month + (m_offset || ' months')::interval)::date;
        m_end := (m_start + interval '1 month')::date;
        suffix := to_char(m_start, 'YYYY_MM');
        ts_start := to_char(m_start, 'YYYY-MM-DD') || ' 00:00:00+00';
        ts_end := to_char(m_end, 'YYYY-MM-DD') || ' 00:00:00+00';

        EXECUTE format(
            'CREATE TABLE %I PARTITION OF link_clicks_hourly FOR VALUES FROM (%L) TO (%L)',
            'link_clicks_hourly_' || suffix, ts_start, ts_end
        );
    END LOOP;
END $$;

CREATE TABLE link_clicks_hourly_default PARTITION OF link_clicks_hourly DEFAULT;

GRANT SELECT ON link_clicks_hourly TO shortlink_tenant;

COMMENT ON TABLE link_clicks_hourly IS '每条链接按 UTC 整点小时的点击聚合（按 hour 月分区，默认保留 30 天）';
COMMENT ON COLUMN link_clicks_hourly.hour IS 'UTC 整点时间';
COMMENT ON COLUMN link_clicks_hourly.bot_clicks IS '该小时内机器人/预览抓取器的点击数';
