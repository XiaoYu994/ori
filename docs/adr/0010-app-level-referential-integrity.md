# 0010. 引用完整性放在应用层，不使用数据库外键

- 状态：Accepted
- 日期：2026-11-13
- 相关：`0026`, `0028`；域内一致性措施见 [links.md](../domains/links.md) 与 [auth-tenancy.md](../domains/auth-tenancy.md)

## 决策总览

全库业务表**不使用数据库外键（`FOREIGN KEY`）和 `ON DELETE/UPDATE CASCADE`**。所有引用完整性、存在性校验、并发锁协调与跨表清理均由应用层在显式数据库事务内保证，并为所有引用列显式建立二级索引。

## 背景与备选方案

- 遵循高并发与可分片工程约束（参考《阿里巴巴 Java 开发手册》原则）：避免大表外键触发器带来的级联更新风暴、父子行隐式锁争抢，并为未来按租户分库分片或把部分表迁出主库留出无痛演进空间（跨分片物理上无法维持外键）。
- 代价是数据库不再在 DDL 层兜底，因此必须在应用层通过固定模式守住一致性。

## 关键不变量

1. **写入前校验父行**：`Create`、`IssueAPIKey` 等写路径显式验证目标租户存在（不存在返回 `ErrTenantNotFound`，禁止遗留孤儿旁路）。
2. **并发互斥防孤儿**：绑标签（`syncLinkTagsTx`）前按 `id ASC` 对目标 `tags` 行加 `FOR SHARE` 锁，与 `DeleteTag` 的 `FOR UPDATE` 严格互斥，防止并发删标签留下 `link_tags` 孤儿行；`BindIdentityToUser`/`UnlinkUserIdentity` 与建组织先锁 `users FOR UPDATE`。
3. **固定锁序与异步清理**：点击批写与删链先锁 `links`；`PermanentDelete` 同事务清理 `link_tags` 并经 `TxHook` 入队 `link.purge_stats` 异步按完整主键元组分批清空分区统计表，不把级联删扫塞入在线事务。
4. **允许保留历史痕迹的例外**：`audit_logs` 在成员移出、短链彻底删除或 API Key 吊销后仍保留历史记录以供溯源，属刻意为之的不可变设计。

## 不做什么

- **不为了省事务代码加回数据库外键与级联**；如未来彻底放弃分片且确认转回库级外键，须在对账无孤儿行后统一追加 `NOT VALID` + `VALIDATE CONSTRAINT`。

## 后果

- 写路径减少父表隐式系统触发器开销，导入、分区 `DROP TABLE` 与分批清理不受外键顺序钳制；代价是所有新写路径必须自觉遵循锁序与存在性校验并由集成测试看护。
