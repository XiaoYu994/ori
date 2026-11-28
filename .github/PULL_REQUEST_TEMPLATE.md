## 变更摘要

<!-- 简要说明本次改动解决的问题、背景与影响范围 -->

## 自查清单

- [ ] **设计同步**：业务功能或边界变更已同步更新对应领域文档（`docs/domains/*.md`）、[api/openapi.yaml](../api/openapi.yaml)（`make web-gen-api`）及受影响活文档（`docs/architecture.md` / `docs/runbook.md` / `docs/roadmap.md`）；仅涉及高逆转成本架构取舍时新增精简 ADR（`docs/adr/`）
- [ ] **代码与边界检查**：已运行 `make verify`（含 `fmt-check` / `vet` / `test-unit` / `arch-check` / `doc-check` / `mod-check` / `docker-version-check` / `lint` / `build`）
- [ ] **集成与冒烟**：改动 Go 行为或数据库迁移时，已运行 `make selfcheck`
- [ ] **前端检查**：改动 `web/` 时，已运行 `make web-check`
- [ ] **数据与安全**：新增租户表已授权 `ori_tenant` 并配置 fail-closed RLS；无硬编码密钥或绕过边界逻辑
