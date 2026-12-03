-- 闭环 D1（Validate & Contract）：低锁校验新约束生效，并收缩淘汰旧的全局唯一短码约束与 8 位定长约束。
SET lock_timeout = '3s';

ALTER TABLE links VALIDATE CONSTRAINT ck_links_domain_id_positive;
ALTER TABLE links VALIDATE CONSTRAINT ck_links_code_slug_format;

ALTER TABLE links DROP CONSTRAINT IF EXISTS ck_links_code_format;
ALTER TABLE links DROP CONSTRAINT IF EXISTS links_code_key;

COMMENT ON INDEX uq_links_domain_code IS '按域名作用域（NULL 规范为 0）+ 短码全局唯一索引，支持跨域名同短码与软删占位防串链';
COMMENT ON INDEX idx_links_tenant_domain_id IS '按租户与自定义域名倒序扫描活跃短链列表';
