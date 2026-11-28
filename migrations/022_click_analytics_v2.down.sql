-- 回滚点击分析详情升级（ADR 0038）。
SET lock_timeout = '3s';

DROP TABLE IF EXISTS link_clicks_hourly;

DELETE FROM link_dimension_daily
WHERE dimension IN ('country', 'os', 'browser', 'trigger');

ALTER TABLE link_dimension_daily
    DROP CONSTRAINT ck_link_dimension_daily_dimension,
    ADD CONSTRAINT ck_link_dimension_daily_dimension
        CHECK (dimension IN ('referrer', 'device', 'client'));

COMMENT ON TABLE link_dimension_daily IS '按天、按维度的点击聚合，dimension 为 referrer、device、client（按 day 月分区）';

ALTER TABLE link_clicks_daily
    DROP CONSTRAINT IF EXISTS ck_link_clicks_daily_bot_bounds,
    DROP COLUMN IF EXISTS bot_clicks;

ALTER TABLE links
    DROP COLUMN IF EXISTS last_clicked_at;
