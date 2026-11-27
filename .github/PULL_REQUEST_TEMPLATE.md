## 变更摘要

<!-- 简要说明本次改动解决的问题、背景与影响范围 -->

## 自查清单

- [ ] **设计同步**：涉及架构、表结构或对外协议变更时，已先立/更新 ADR（`docs/adr/`）并同步受影响文档（`docs/api.md` / `docs/architecture.md` / `docs/runbook.md`）
- [ ] **代码与边界检查**：已运行 `make verify`（含 `fmt-check` / `vet` / `test-unit` / `arch-check` / `mod-check` / `docker-version-check` / `lint` / `build`）
- [ ] **集成与冒烟**：改动 Go 行为或数据库迁移时，已运行 `make selfcheck`
- [ ] **前端检查**：改动 `web/` 时，已运行 `make web-check`
- [ ] **数据与安全**：新增租户表已授权 `shortlink_tenant` 并配置 fail-closed RLS；无硬编码密钥或绕过边界逻辑
