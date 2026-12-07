-- 在线并发创建 (tenant_id, code) 组合索引，覆盖 RLS 下按短码点查与批量加锁（PG 17 RLS 将 CoalesceExpr 视作非 leakproof，无法下推 uq_links_domain_code；严格单文件单语句）。
CREATE INDEX CONCURRENTLY idx_links_tenant_code ON links (tenant_id, code);
