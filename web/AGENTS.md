# web/AGENTS.md

本文件只保留 `web/` 前端控制台的硬性边界与反模式红线；目录导读、React 概念对照与新增页面步骤见 [web/README.md](README.md)，全局协作与提交规范见根目录 [AGENTS.md](../AGENTS.md)。

## 验证命令

- 改动 `web/` 任意文件后提交前必跑 `make web-check`（`prettier --check` + `tsc --noEmit` + `eslint` + `vitest` + `vite build`）；格式化用 `make web-fmt`。
- 若改动涉及前后端契约或控制台静态托管，同步跑 Go 侧 `make verify` / `make selfcheck`。

## 架构边界与反模式红线

1. **单向依赖与领域隔离**：
   - `src/lib/`（零业务零 UI）、`src/components/`（零业务）与 `src/features/<domain>/` 领域隔离边界均由 `web/eslint.config.js` 自动拦截（同时开启 type-checked Promise 与穷举检查）；**新增 `src/features/<domain>/` 目录时必须同步将 `<domain>` 登记到 `FEATURE_DOMAINS`**，否则会静默脱离跨领域规则保护。
   - `src/features/<domain>/` 之间默认隔离，仅允许复用 `features/auth/`（角色、权限、`capabilities`）或明确只读的受控跨领域导出（如 `api-keys` 复用 `members/api`、`links` 复用 `audit/{api,audit-display,AuditTimeline}`），禁止领域间循环依赖或反向依赖 `app/{router,AuthGuard,ConsoleLayout}`；各领域类型、Query Keys 与 Hooks 统一放在各自 `api.ts`，不拆全局 `services/`、`types/`、`hooks/`。
   - `src/lib/api-client.ts` 不得硬编码业务路径前缀；跳过全局 401 跳转由调用方显式传 `skipAuthRedirect: true`。

2. **单一事实来源（Single Source of Truth）**：
   - **API 端点**统一走 `src/lib/endpoints.ts`（`ENDPOINTS`）；**前端路由**统一走 `src/app/routes.ts`（`ROUTE_PATTERNS` / `routes.*`）配合 `useMatch` / `useParams`。禁止在业务代码中手写 `"/api/v1/..."` 或用 `location.pathname.split('/')` 硬切路由。
   - **后端登录方式与可选特性**统一以 `GET /api/v1/capabilities`（`features/auth/api.ts` 的 `useCapabilities` / `useWebhooksEnabled` / `useAnalyticsEnabled` / `usePublicBaseUrl`）为准，禁止前端硬编码特性开关或登录入口；新增可选特性页面或功能必须接入能力感知降级。

3. **状态管理、UI 与类型安全**：
   - 服务端数据统一走 TanStack Query（`useQuery` / `useInfiniteQuery` / `useMutation`），query 函数透传 `signal`，写操作后只精准 `invalidateQueries` 受影响缓存键（创建短链同步失效 `authKeys.me`）；**禁止在 `useEffect` 中手写 `fetch` + `setState`**。
   - 复用弹窗表单通过传 `key` 重置状态，**禁止在 `useEffect` 里 `setState` 同步 props**；`OrgContext` 只放当前用户与当前组织成员信息。
   - **禁止 `window.confirm` / `window.alert`**（统一用 `<ConfirmDialog />` 与 `sonner` 的 `toast`）；面向用户文案用清晰中文，禁止裸露后端英文错误码或内部技术术语（翻译集中于 `src/lib/error-messages.ts`）。
   - 禁止无理由使用 `any` 或 `!` 非空断言绕过 `noUncheckedIndexedAccess`；注释格式同根仓库（单行 `//`，多行 `/* ... */` 块内行首不加 `*`）。

4. **安全、守卫与故障追踪红线**：
   - **一次性敏感凭证**：连续签发或轮换密钥时必须向 `<OneTimeSecretBanner>` 传入密钥值作为 `key` 重置遮罩与确认态；复制敏感值时必须给 `<CopyButton>` 传入不含明文的 `fallbackMessage`，禁止剪贴板失败时经 `toast` 泄露明文。
   - **表单校验与提交态保护**：业务表单统一使用 `noValidate` 走中文受控校验；后端按字节限长的字段（组织名、API Key 名称、`return_to`）须用 `TextEncoder` 按 UTF-8 字节长度校验，禁止用 `string.length` 或 HTML `maxLength` 替代；提交中（`isPending`）弹窗须在 `onOpenChange` 拦截误关闭。
   - **鉴权守卫、故障追踪与 CSP 边界**：判断 `/me` 未登录统一复用 `isMeUnauthenticatedError`（禁止把 5xx 或断网当未登录跳转 `/login`）；页面与区块加载失败的 `<ErrorAlert>` 须透传 `error` 以在 5xx 时展示可复制的 `X-Request-ID`；新增受保护入口需接入 `setUnauthorizedHandler` 与 `subscribeAuthLogout`；[webhandler.go](../internal/console/webhandler.go) 下发严格 CSP（`script-src 'self'`、`img-src 'self' data:`、`frame-ancestors 'none'` 等），禁止引入外部 CDN 脚本/样式/字体或内联脚本。

## 测试约束

- 使用 Testing Library 按用户可见的 role、label 和文案交互断言，不测组件内部 state；业务页面测试复用 `src/test/test-utils.tsx` 的 `renderWithOrg` 与 `jsonResponse`，每个测试在 `afterEach` 恢复 mocks（`vi.restoreAllMocks()`）。
- 测试涉及能力开关的页面或布局时，需在 mock 中显式覆盖 `/api/v1/capabilities` 响应。
