-- 闭环 A2：扩展 sessions 元数据以支撑多设备活跃会话查看与治理（ADR 0039）。
-- 严禁对 last_seen_at / last_ip / user_agent 建索引，保护 PostgreSQL HOT Update；
-- 不为 last_seen_at 加与 created_at 的比较约束，保持与 api_keys.last_used_at 同构并允许维护/回测校准。
SET lock_timeout = '3s';

ALTER TABLE sessions
    ADD COLUMN user_agent   TEXT        NOT NULL DEFAULT '',
    ADD COLUMN last_ip      TEXT        NOT NULL DEFAULT '',
    ADD COLUMN last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ADD CONSTRAINT ck_sessions_user_agent_length CHECK (octet_length(user_agent) <= 512),
    ADD CONSTRAINT ck_sessions_last_ip_length CHECK (octet_length(last_ip) <= 64);

COMMENT ON COLUMN sessions.user_agent IS '登录建档及节流刷新的客户端 User-Agent，按 UTF-8 截断至 512 字节';
COMMENT ON COLUMN sessions.last_ip IS '最近一次经过可信代理规则校验的客户端 IP；合法 IP 规范化文本最长 64 字节';
COMMENT ON COLUMN sessions.last_seen_at IS '最近活跃时间，仅按 5 分钟节流窗口更新且严禁建索引以保护 HOT Update';
