-- 闭环 D1（Expand）：事务外在线并发创建 (domain_id, code) 组合唯一索引（严格单文件单语句）。
CREATE UNIQUE INDEX CONCURRENTLY uq_links_domain_code ON links (COALESCE(domain_id, 0), code);
