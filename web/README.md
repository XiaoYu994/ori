# Ori Web Console（React 学习与演进指南）

本目录是 Ori 的独立前端控制台，采用 **React 19 + TypeScript + Vite + Tailwind CSS v4 + Radix UI（shadcn/ui 风格）+ React Router v7 + TanStack Query v5 + Vitest + Prettier**。

它与 Go 后端保持完全解耦（Go 侧 `make verify` 不依赖 Node.js），同时沿用了与本仓库 Go 代码相同的**按业务领域分包、边界清晰、护栏齐全**的工程风格。前端详细开发规范与架构边界见 [web/AGENTS.md](AGENTS.md)。

---

## 常用命令

在仓库根目录执行（或在 `web/` 下直接跑 `pnpm ...`）：

```bash
make web-install   # 安装前端依赖
make web-gen-api   # 从 api/openapi.yaml 生成 src/lib/openapi.generated.ts
make web-fmt       # Prettier 自动格式化 web/ 源码与配置
make web-fmt-check # 仅校验格式（不修改文件）
make web-check     # 完整检查：prettier 校验 + tsc 类型检查 + eslint + vitest 测试 + vite build
make web-lint      # 仅跑 ESLint（含 react-hooks 与 TypeScript 规则）
make web-test      # 仅跑 Vitest + Testing Library 测试
make web-build     # 构建静态产物到 web/dist
make web-dev       # 启动 Vite 热更新（默认 http://127.0.0.1:5173，同源代理 /api 与 /r）
```

单端口同源运行（推荐快速体验，无需改 OIDC 回调端口）：

```bash
make web-build
# 在 config.yaml 中设置 console.web_dist_dir: "web/dist"（并在 .env 中设 ORI_CONFIG=config.yaml）
make run-console
```

---

## 目录结构（对照 Go / Java 后端思维）

```txt
web/src/
├── main.tsx                # 启动装配入口（类似 Go cmd/console/serve.go）
├── env.d.ts                # Vite 客户端环境类型声明
├── index.css               # Tailwind v4 入口 + shadcn 语义色变量
├── lib/                    # 零业务路径耦合的基础设施（类似 Go internal/platform/httpx）
│   ├── endpoints.ts        # 后端 /api/v1 端点集中注册表（Single Source of Truth）
│   ├── constants.ts        # 跨模块业务常量（名称字节上限、分页大小等）
│   ├── api-client.ts       # 同源 fetch 封装、X-Org-ID、AbortSignal/超时、Request-ID、skipAuthRedirect
│   ├── analytics-prefs.ts  # 访问分析「隐藏爬虫」等本地偏好持久化读写
│   ├── auth-broadcast.ts   # 跨标签页登出同步（BroadcastChannel + storage 回退）
│   ├── chunk-reload.ts     # 发布期过期 Chunk 404 的 30 秒冷却自动刷新自愈
│   ├── event-source.ts     # 基于 fetch + ReadableStream 的同源 SSE 客户端、断线退避重连与静默看门狗
│   ├── last-org.ts         # 最近访问组织 ID 的本地持久化读写
│   ├── error-messages.ts   # 编译期穷举 Record<ErrorCode, string> 错误文案映射与域名/导入错误翻译
│   ├── form-helpers.ts     # Zod + React Hook Form 公共校验、UTF-8 字节/控制字符校验与字段回填辅助
│   ├── openapi.generated.ts # 由 api/openapi.yaml 经 make web-gen-api 生成的契约类型（勿手改）
│   ├── query-client.ts     # TanStack Query 全局实例工厂、默认重试与 403/ORG_NOT_FOUND 权限刷新
│   ├── rate-limit.ts       # 全局 429 限流窗口状态与 Retry-After 实时倒计时
│   ├── short-url.ts        # 公开短链 URL 拼接、splitShortLabel 展示拆分、二维码 ?qr=1 标记与短码校验
│   ├── use-document-title.ts # 浏览器标签页标题 Hook
│   ├── use-idempotency-key.ts # 草稿级 Idempotency-Key 复用与轮换 Hook
│   ├── cn.ts               # clsx + tailwind-merge 样式合并
│   └── format.ts           # 时间/数字格式化与剪贴板辅助
├── components/             # 零业务 UI 原语与通用组件（不 import features/）
│   ├── ui/                 # shadcn/ui 风格原语（Button/Badge/Card/Dialog/Select/SegmentedControl...）
│   ├── ErrorBoundary.tsx   # 渲染期异常与 Chunk 失败兜底（类似 Go recoverer 中间件）
│   ├── ErrorAlert.tsx      # 统一错误横幅（含 429 倒计时冷却）与 X-Request-ID 展示
│   ├── RateLimitBanner.tsx # 全局顶部限流冷却横幅
│   ├── ConfirmDialog.tsx   # 通用二次确认弹窗（替代 window.confirm）
│   ├── CopyButton.tsx      # 一键复制按钮 + 状态反馈
│   ├── CountryStampGrid.tsx # 国家/地区邮戳明信片网格
│   ├── PaperDonutChart.tsx # 纸墨手绘交互环形分布图
│   ├── QRCodeCard.tsx      # 本地离线二维码渲染与 PNG 下载
│   ├── QRCodeDialog.tsx    # 二维码独立预览弹窗
│   ├── ShortLinkLabel.tsx  # 短链域名弱化与短码突出展示组件
│   ├── StampAvatar.tsx     # 锯齿邮票徽标（域名 / 组织 / 用户头像）
│   ├── TriggerSplitCard.tsx # 直接访问与二维码扫码分流对比卡
│   ├── EmptyState.tsx      # 统一空状态
│   └── PageHeader.tsx      # 页面标题与操作区
├── app/                    # 应用壳层：路由表、鉴权守卫、侧边栏布局与 OrgContext
│   ├── routes.ts           # 前端路由模式与类型安全路径构造器（Single Source of Truth）
│   ├── router.tsx          # React.lazy + Suspense 路由级按需拆包声明（/login、/onboarding、/settings/account、/orgs/:orgId/*）
│   ├── AuthGuard.tsx       # 会话守卫、全局 401 回跳与租户/纯用户级路由校验
│   ├── org-context.ts      # 当前组织上下文（类似 Go request context 中的 Principal）
│   └── ConsoleLayout.tsx   # 侧边栏、组织切换下拉、月度配额条、移动端抽屉与用户级外壳 UserConsoleLayout
└── features/               # 按业务领域分包（对齐 Go internal/{identity,link,console}）
    ├── account/            # 个人账号设置、多身份绑定/解绑与多设备活跃会话治理
    ├── auth/               # 登录页（OIDC/GitHub/Phone & Email OTP）、/me 与 /capabilities、角色权限辅助
    ├── orgs/               # 首次无组织引导页、新建组织弹窗
    ├── overview/           # 组织级宏观数据看板（对比趋势 SVG 图、多维分布、热门短链与按标签分析）
    ├── links/              # 短链列表（游标/标签交并集/URL 同步/回收站）、乐观更新与并发 409、标签管理、统计页与操作历史
    ├── domains/            # 自定义品牌域名绑定、DNS TXT 所有权验证引导、CNAME/A 接入提示与强制删除
    ├── members/            # 成员列表/改角色/移出、邀请列表/直兑落地页/发起/撤销
    ├── api-keys/           # API Key 列表（名称/最近使用）、按 scope 签发（明文一次性展示+cURL）、吊销
    ├── webhooks/           # Webhook 订阅管理、密钥轮换/一次性展示、测试 Ping 与投递记录抽屉
    └── audit/              # 组织操作审计日志（时间窗/目标/请求号/JSONB 筛选、复合游标与可复用 AuditTimeline）
```

---

## 给 Java / Go 工程师的 6 个 React 核心概念对照

阅读代码时可以按这个顺序理解：

1. **服务端状态 vs 客户端状态（为什么用 TanStack Query 而不是 `useEffect`）**
   - 列表、详情、成员、统计都属于 **Server State**（事实在 PostgreSQL 里，浏览器只是缓存）。
   - `features/*/api.ts` 里的 `useQuery` / `useInfiniteQuery` / `useMutation` 用 `queryKey` 做缓存键（类比 Redis key `ori:v2:link:<host>:<code>`），透传 `AbortSignal` 自动防竞态，写完后 `invalidateQueries` 精准失效。
   - 弹窗是否打开、输入框草稿属于 **UI State**，就近放在组件 `useState` 里即可。
2. **React Context 的正确边界（`src/app/org-context.ts`）**
   - 就像 Go 里只把 `Principal` 放进 `context.Context`，不要把业务数据塞进 Context；这里只放当前登录用户和当前 `:orgId` 对应的组织成员信息，供子页面通过 `useCurrentOrg()` 读取。
3. **路由即状态（`src/app/router.tsx`）**
   - 把当前组织和子页面放进 URL（`/orgs/:orgId/links/:code`），刷新不丢状态、浏览器前进后退天然可用，并且和 Go 后端 `?return_to=` + `webhandler.go` 的 SPA fallback 完美闭环。
4. **用 `key` 重置表单，而不是 `useEffect` 同步 props（`features/links/LinkFormDialog.tsx`）**
   - React 里最容易踩坑的是“在 `useEffect` 里 `setState`”。通过给子表单传 `key={editingLink ? editingLink.code : 'new'}`，打开不同记录时 React 会自动销毁重建干净状态。
5. **组合模式与 shadcn/ui 原语（`src/components/ui/`）**
   - Radix 解决无障碍焦点管理、ESC 关闭、Portal 遮罩层等底层难题，我们只在 `components/ui/` 里用 Tailwind + `cva` 定义视觉变体；代码完全留在仓库里，随时可看可改。
6. **组件测试思路（`features/*/*.test.tsx`）**
   - Testing Library 提倡像真实用户一样按角色和文案查元素（`getByRole`、`findByText`），不测内部 state 实现细节；`test-utils.tsx` 里的 `renderWithOrg` 类比 Go 的 `httptest` 测试夹具。

---

## 后续扩展新页面怎么加

只需四步，不改现有业务模块（更多规范见 [web/AGENTS.md](AGENTS.md)）：

1. 在 `src/lib/endpoints.ts` 注册后端端点，在 `src/app/routes.ts` 注册路由模式与构造函数；
2. 新建 `src/features/<domain>/`（参考 `src/features/webhooks/` 或 `src/features/audit/`），放 `api.ts`（query keys + hooks）、页面/弹窗组件与对应测试，并将 `<domain>` 同步登记到 `web/eslint.config.js` 的 `FEATURE_DOMAINS`；
3. 在 `src/app/router.tsx` 的 `/orgs/:orgId` 下挂载路由，并在 `src/app/ConsoleLayout.tsx` 的 `navItems` 数组里加导航入口（若是可开关的外围特性，同步在导航与页面内接入 `features/auth/api.ts` 的 `capabilities` hook 控制显隐）；
4. 运行 `make web-check` 校验格式、类型、Lint、测试与构建。

---

## UI / UX 上线自检清单

新增页面或改版既有视图时，对照以下 9 条逐一自检（完整规则见 [web/AGENTS.md](AGENTS.md) 第 3、5 节）：

1. **下拉控件**：全部使用 `src/components/ui/select.tsx`，无原生 `<select>`。
2. **纸墨视觉统一**：内容卡片、列表容器与页头保持 `ink-box` / `border-ink` 墨线与荧光笔点缀统一，行内危险操作用 `destructiveOutline`，确认弹窗才用 `destructive`。
3. **不暴露主键**：个人资料、有名称的 API Key 与 Webhook 标题行不展示数据库自增 `#id`。
4. **字号与数字**：正文、徽章、图表坐标与说明文字不小于 `text-xs`（12px），数字带 `tabular-nums`。
5. **文案降噪与按需刷新**：不保留「已加载 N 条」统计条、复述标题的副标题，不平铺冗长脚注，不向用户暴露 `FEATURE_*` 等环境变量名；仅概览/统计/审计等实时观测视图保留图标刷新按钮 + `<Tooltip>`，配合窗口聚焦自动保鲜。
6. **错误态互斥**：接口请求失败且尚无数据时，只显示 `<ErrorAlert>`（保留 `X-Request-ID` 展示），不同时渲染 `<EmptyState>`。
7. **窄屏安全**：多列网格显式含 `grid-cols-1`，直接子卡片带 `min-w-0`，在 390px 宽度无横向溢出。
8. **克制的高效交互**：可逆操作支持即点执行 + `toast` 撤销；仅保留直觉型快捷键（`/` 搜索、`Esc` 退出、空白处粘贴网址），并在输入框与弹窗打开时自动退让。
9. **组件体量与状态隔离**：页面组件作为薄编排层建议 ≤ 500 行（非测试源码受 `web/eslint.config.js` 的 900/650 行门禁保护），按独立状态边界就近拆入同域子组件或 `use*.ts` Hook，隔离高频输入重渲染并收口桌面/移动重复筛选配置。
