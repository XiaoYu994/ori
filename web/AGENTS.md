# web/AGENTS.md

本文件只保留 `web/` 前端控制台的硬性边界与反模式红线；目录导读、React 概念对照与新增页面步骤见 [web/README.md](README.md)，全局协作与提交规范见根目录 [AGENTS.md](../AGENTS.md)。

## 验证命令

- 改动 `web/` 任意文件后提交前必跑 `make web-check`（`prettier --check` + `tsc --noEmit` + `eslint` + `vitest` + `vite build`）；格式化用 `make web-fmt`。
- 若改动涉及前后端契约或控制台静态托管，同步跑 Go 侧 `make verify` / `make selfcheck`。

## 架构边界与反模式红线

1. **单向依赖与领域隔离**：
   - `src/lib/`（零业务零 UI）、`src/components/`（零业务）与 `src/features/<domain>/` 领域隔离边界均由 `web/eslint.config.js` 自动拦截（同时开启 type-checked Promise、穷举检查及非测试源码体量上限 `max-lines` / `max-lines-per-function`）；**新增 `src/features/<domain>/` 目录时必须同步将 `<domain>` 登记到 `FEATURE_DOMAINS`**，否则会静默脱离跨领域规则保护。
   - `src/features/<domain>/` 之间默认隔离，仅允许复用 `features/auth/`（角色、权限、`capabilities`）或明确只读的受控跨领域导出（如 `api-keys` 复用 `members/api`、`links` 复用 `audit/{api,audit-display,AuditTimeline}`），禁止领域间循环依赖或反向依赖 `app/{router,AuthGuard,ConsoleLayout}`；各领域类型、Query Keys 与 Hooks 统一放在各自 `api.ts`，不拆全局 `services/`、`types/`、`hooks/`。
   - `src/lib/api-client.ts` 不得硬编码业务路径前缀；跳过全局 401 跳转由调用方显式传 `skipAuthRedirect: true`。

2. **单一事实来源（Single Source of Truth）**：
   - **API 端点**统一走 `src/lib/endpoints.ts`（`ENDPOINTS`）；**前端路由**统一走 `src/app/routes.ts`（`ROUTE_PATTERNS` / `routes.*`）配合 `useMatch` / `useParams`。禁止在业务代码中手写 `"/api/v1/..."` 或用 `location.pathname.split('/')` 硬切路由。
   - **后端登录方式与可选特性**统一以 `GET /api/v1/capabilities`（`features/auth/api.ts` 的 `useCapabilities` / `useWebhooksEnabled` / `useAnalyticsEnabled` / `usePublicBaseUrl`）为准，禁止前端硬编码特性开关或登录入口；新增可选特性页面或功能必须接入能力感知降级。

3. **状态管理、UI 与类型安全**：
   - 服务端数据统一走 TanStack Query（`useQuery` / `useInfiniteQuery` / `useMutation`），query 函数透传 `signal`，写操作后只精准 `invalidateQueries` 受影响缓存键（创建短链同步失效 `authKeys.me`）；**禁止在 `useEffect` 中手写 `fetch` + `setState`**。
   - 复用弹窗表单通过传 `key` 重置状态，**禁止在 `useEffect` 里 `setState` 同步 props**；`OrgContext` 只放当前用户与当前组织成员信息。
   - **页面薄编排与状态隔离拆分（防 God Component）**：页面组件应保持为薄编排层（建议单组件 ≤ 500 行，`web/eslint.config.js` 对非测试源码设 `max-lines: 900` 与 `max-lines-per-function: 650` 硬门禁）。当出现以下任一信号时，直接在当前 `features/<domain>/` 内按**独立状态边界**就近拆出子组件或 `use*.ts` Hook（禁止拆成大量 50 行多层透传碎文件）：① 高频输入表单、独立 Tab 或抽屉应下沉子组件以隔离输入重渲染（极少量跨区命令式触发如粘贴聚焦使用 React 19 `ref` + `useImperativeHandle`，不把高频输入态上提到整页）；② URL 查询参数同步/防抖、批量多选状态机、全局快捷键/粘贴监听应抽入同域 `use*.ts` Hook 并收口唯一一份 `anyModalOpen` 判定；③ 桌面端与移动端筛选/操作栏必须共用同一配置与组件，禁止相隔数百行维护两份相似状态/排序表单。
   - **禁止 `window.confirm` / `window.alert`**（统一用 `<ConfirmDialog />` 与 `sonner` 的 `toast`）；面向用户文案用清晰中文，禁止裸露后端英文错误码或内部技术术语（翻译集中于 `src/lib/error-messages.ts`）。
   - 禁止无理由使用 `any` 或 `!` 非空断言绕过 `noUncheckedIndexedAccess`；注释格式同根仓库（单行 `//`，多行 `/* ... */` 块内行首不加 `*`）。

4. **安全、守卫与故障追踪红线**：
   - **一次性敏感凭证**：连续签发或轮换密钥时必须向 `<OneTimeSecretDialog>` / `<OneTimeSecretView>` 传入密钥值作为 `key` 重置遮罩与复制态；复制敏感值时必须给 `<CopyButton>` 传入不含明文的 `fallbackMessage`，禁止剪贴板失败时经 `toast` 泄露明文。
   - **表单校验与提交态保护**：业务表单统一使用 `noValidate` 走中文受控校验；后端按字节限长的字段（组织名、API Key 名称、搜索词、`return_to` 等）须复用 `src/lib/form-helpers.ts` 的 `utf8ByteLength` / `hasControlChars`（禁止在业务页面重复 `new TextEncoder()` 或用 `string.length` / HTML `maxLength` 替代）；提交中（`isPending`）弹窗须在 `onOpenChange` 拦截误关闭。
   - **鉴权守卫、故障追踪与 CSP 边界**：判断 `/me` 未登录统一复用 `isMeUnauthenticatedError`（禁止把 5xx 或断网当未登录跳转 `/login`）；页面与区块加载失败的 `<ErrorAlert>` 须透传 `error` 以在 5xx 时展示可复制的 `X-Request-ID`；新增受保护入口需接入 `setUnauthorizedHandler` 与 `subscribeAuthLogout`；个人设置等无须绑定当前组织或兼容无组织用户的控制台页面在 `src/app/AuthGuard.tsx` 中复用 `UserRouteGuard` + `UserConsoleLayout`；[webhandler.go](../internal/console/webhandler.go) 下发严格 CSP（`script-src 'self'`、`img-src 'self' data:`、`frame-ancestors 'none'` 等），禁止引入外部 CDN 脚本/样式/字体或内联脚本。

5. **视觉设计、文案与交互规范（新增功能必须遵守）**：
   - **纸墨手绘 + 荧光笔视觉统一**：全站保持暖纸底（`bg-paper` / `bg-card`）与清晰墨线轮廓（`ink-box`、`border-ink` / `border-ink/75`、`ink-shadow` / `ink-shadow-sm`）的视觉统一，禁止把内容卡片淡化为普通浅灰边导致上下风格割裂。主标题使用 `PageHeader` 荧光黄下划线，概览/统计核心 KPI 使用 `hl-swipe-*` 荧光笔底条配墨框图标块，主 CTA（`variant="highlight"`）与导航/分段选中态保留荧光黄；行内危险操作统一使用 `variant="destructiveOutline"`，实心红（`variant="destructive"`）仅保留给 `<ConfirmDialog>` 确认提交按钮。所有禁用态主/彩按钮须保持低对比灰阶。
   - **12px 字号下限、排版与禁止裸露主键**：禁止使用 `text-[10px]`，正经可读文案、徽章、次级元信息与图表刻度下限为 `text-xs`（12px）；数值、统计对比与计数统一使用 `tabular-nums`，短链路径统一用 `<ShortLinkLabel />` 弱化域名前缀、突出 `code` 主体并保留连续无障碍文本，长字符串截断（`truncate`）须配完整 `title` 或 `<Tooltip>`。禁止在个人资料、有名称的 API Key、Webhook 订阅等面向用户的标题行旁裸露数据库自增 ID（`#id`）。
   - **组件语义分工与图表标准**：所有下拉选择必须使用 `@/components/ui/select`（基于 Radix Select，禁止使用原生 `<select>` 以免在 Chromium 出现双箭头）；`<StampAvatar>` 是全站统一的齿孔邮票视觉锚点，用于**短链卡片（按目标域名 `host` 首字母）、组织切换器与人员头像**；回收站卡片使用虚线墨框配 `.stamp-archived` 倾斜归档邮戳；数据可视化按维度语义选用组合呈现——趋势对比图保留手绘斜线填充（SVG `<pattern>`）配紧凑自适应 12px 刻度纵轴（UTC 当日未完结节点用虚线与空心点区分），设备/浏览器/系统使用 `PaperDonutChart` 纸墨环形图，访问方式（直达 vs 扫码）使用 `TriggerSplitCard` 双色斜线比例卡，国家/地区使用 `CountryStampGrid` 邮戳明信片网格，标签聚合使用彩色便签卡，来源域名使用双行轨道条（避免全页重复单一横向柱状图）；作用于整页多卡片的全局过滤开关（如「隐藏爬虫」）放在 `PageHeader` 操作区而非单个图表内部；`compact` 行列表中正常 `active` 状态省略绿点仅保留异常态。
   - **文案精简、扁平结构与错误态互斥**：个人设置等分组列表采用扁平单层 `ink-box` + `divide-y` 分区，禁止「卡片套卡片」；列表页不加无意义的「已加载 N 条」汇总，页面头部不写复述标题的副标题；仅数据概览、单链统计、审计日志与异步明细抽屉保留独立刷新图标按钮 + `<Tooltip>`（配合全局窗口聚焦保鲜，低频配置与常规列表页不堆砌刷新按钮）；统计口径、UTC 时区与保留期限说明收入 `Info` 触发的 `<Tooltip>`，禁止平铺冗余脚注或向用户暴露服务端环境变量名（如 `FEATURE_*`）；加载失败且当前无缓存数据时只展示 `<ErrorAlert>`，禁止与 `<EmptyState>` 同时渲染；两列及以上响应式网格须显式带 `grid-cols-1` 与子元素 `min-w-0` 防止窄屏横向溢出。
   - **克制的高效交互范式**：可逆的软删除（如短链移入回收站）点击即执行并在 `toast` 中提供「撤销」动作，仅不可逆删除（彻底删除、吊销密钥、移出成员、删除订阅等）使用 `<ConfirmDialog>`；高频创建动作完成后自动复制链接并附带快捷反馈；网页端只保留零学习成本直觉快捷键（`/` 搜索、`Esc` 退出批量态或浮层、空白处 `Ctrl/Cmd+V` 识别链接），须避开输入焦点与已打开弹窗，不做重度单字母键盘流或复杂快捷键配置面板。

## 测试约束

- 使用 Testing Library 按用户可见的 role、label 和文案交互断言，不测组件内部 state；业务页面测试复用 `src/test/test-utils.tsx` 的 `renderWithOrg` 与 `jsonResponse`，每个测试在 `afterEach` 恢复 mocks（`vi.restoreAllMocks()`）。
- 测试涉及能力开关的页面或布局时，需在 mock 中显式覆盖 `/api/v1/capabilities` 响应。
