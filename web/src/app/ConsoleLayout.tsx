import { type ReactNode, Suspense, useState } from 'react';
import {
  BarChart3,
  Check,
  ChevronsUpDown,
  Globe,
  KeyRound,
  Link2,
  Lock,
  LogOut,
  Menu,
  Plus,
  ScrollText,
  Settings,
  SlidersHorizontal,
  Users,
  Webhook,
} from 'lucide-react';
import { NavLink, Outlet, useLocation, useMatch, useNavigate } from 'react-router';
import { toast } from 'sonner';
import { BrandLogo } from '@/components/BrandLogo';
import { DemoModeBanner } from '@/components/DemoModeBanner';
import { ErrorBoundary } from '@/components/ErrorBoundary';
import { RateLimitBanner } from '@/components/RateLimitBanner';
import { StampAvatar } from '@/components/StampAvatar';
import { Skeleton } from '@/components/ui/skeleton';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { Sheet, SheetContent, SheetDescription, SheetTitle } from '@/components/ui/sheet';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import {
  type OrgMembership,
  useAllowOrgCreate,
  useAnalyticsEnabled,
  useDemoAllowedHosts,
  useDemoModeEnabled,
  useDomainsEnabled,
  useEventsEnabled,
  useIsDemoUser,
  useLogout,
  type UserSummary,
  useWebhooksEnabled,
} from '@/features/auth/api';
import {
  canManageAPIKeys,
  canManageWebhooks,
  canReadAuditLogs,
  ROLE_LABELS,
} from '@/features/auth/permissions';
import { CreateOrgDialog } from '@/features/orgs/CreateOrgDialog';
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { formatNumber } from '@/lib/format';
import { setLastOrgId } from '@/lib/last-org';
import { useCurrentOrg } from './org-context';
import { type OrgSection, ROUTE_PATTERNS, routes } from './routes';
import { useOrgEvents } from './use-org-events';

interface NavEntry {
  to: string;
  label: string;
  icon: typeof Link2;
  locked: boolean;
}

interface ConsoleShellProps {
  user: UserSummary;
  org: OrgMembership;
  organizations: OrgMembership[];
  subscribeEvents: boolean;
  children: ReactNode;
}

function ConsoleShell({ user, org, organizations, subscribeEvents, children }: ConsoleShellProps) {
  const location = useLocation();
  const navigate = useNavigate();
  const isOverviewRoute = Boolean(useMatch(ROUTE_PATTERNS.orgOverview));
  const isDomainsRoute = Boolean(useMatch(ROUTE_PATTERNS.orgDomains));
  const isMembersRoute = Boolean(useMatch(ROUTE_PATTERNS.orgMembers));
  const isAPIKeysRoute = Boolean(useMatch(ROUTE_PATTERNS.orgAPIKeys));
  const isWebhooksRoute = Boolean(useMatch(ROUTE_PATTERNS.orgWebhooks));
  const isAuditLogsRoute = Boolean(useMatch(ROUTE_PATTERNS.orgAuditLogs));
  const isOrgSettingsRoute = Boolean(useMatch(ROUTE_PATTERNS.orgSettings));
  const isAccountSettingsRoute = Boolean(useMatch(ROUTE_PATTERNS.accountSettings));
  const logout = useLogout();
  const [createOrgOpen, setCreateOrgOpen] = useState(false);
  const [mobileMenuOpen, setMobileMenuOpen] = useState(false);

  const analyticsEnabled = useAnalyticsEnabled();
  const domainsEnabled = useDomainsEnabled();
  const webhooksEnabled = useWebhooksEnabled();
  const eventsEnabled = useEventsEnabled();
  const demoModeEnabled = useDemoModeEnabled();
  const demoAllowedHosts = useDemoAllowedHosts();
  const allowOrgCreate = useAllowOrgCreate();
  const isDemoUser = useIsDemoUser(user.email);
  const canCreateOrg = allowOrgCreate && !isDemoUser;
  useOrgEvents(org.id, subscribeEvents && eventsEnabled);
  const keysLocked = !canManageAPIKeys(org.role);
  const webhooksLocked = !canManageWebhooks(org.role);
  const auditLocked = !canReadAuditLogs(org.role);

  const coreNav: NavEntry[] = [
    ...(analyticsEnabled
      ? [{ to: routes.orgOverview(org.id), label: '数据概览', icon: BarChart3, locked: false }]
      : []),
    { to: routes.orgLinks(org.id), label: '短链管理', icon: Link2, locked: false },
  ];

  const governanceNav: NavEntry[] = [
    ...(domainsEnabled
      ? [{ to: routes.orgDomains(org.id), label: '自定义域名', icon: Globe, locked: false }]
      : []),
    { to: routes.orgMembers(org.id), label: '成员与邀请', icon: Users, locked: false },
    { to: routes.orgAPIKeys(org.id), label: 'API Keys', icon: KeyRound, locked: keysLocked },
    ...(webhooksEnabled
      ? [
          {
            to: routes.orgWebhooks(org.id),
            label: 'Webhooks',
            icon: Webhook,
            locked: webhooksLocked,
          },
        ]
      : []),
    { to: routes.orgAuditLogs(org.id), label: '审计日志', icon: ScrollText, locked: auditLocked },
    { to: routes.orgSettings(org.id), label: '组织设置', icon: SlidersHorizontal, locked: false },
  ];

  const quotaDisabled = org.link_quota === 0;
  const quotaExceeded = !quotaDisabled && org.link_usage >= org.link_quota;
  const quotaPct = quotaDisabled
    ? 100
    : Math.min(100, Math.round((org.link_usage / org.link_quota) * 100));
  const quotaNearLimit = !quotaDisabled && !quotaExceeded && quotaPct >= 80;
  const quotaCaption = quotaDisabled
    ? '当前组织未开放创建额度，请联系管理员调整'
    : quotaExceeded
      ? '本月配额已用完，下月 1 日自动重置'
      : quotaNearLimit
        ? '本月配额即将用尽，下月 1 日重置'
        : '按每月创建条数计算，删除不返还';

  function handleSwitchOrg(nextOrgId: number) {
    if (nextOrgId === org.id && !isAccountSettingsRoute) return;
    setLastOrgId(nextOrgId);
    const section: OrgSection =
      isOverviewRoute && analyticsEnabled
        ? 'overview'
        : isDomainsRoute && domainsEnabled
          ? 'domains'
          : isMembersRoute
            ? 'members'
            : isAPIKeysRoute
              ? 'api-keys'
              : isWebhooksRoute && webhooksEnabled
                ? 'webhooks'
                : isAuditLogsRoute
                  ? 'audit-logs'
                  : isOrgSettingsRoute
                    ? 'settings'
                    : 'links';
    void navigate(routes.orgSection(nextOrgId, section));
    setMobileMenuOpen(false);
  }

  async function handleLogout() {
    try {
      await logout.mutateAsync();
      toast.success('已退出登录');
      void navigate(routes.login(), { replace: true });
    } catch (err) {
      toast.error(getErrorMessage(err));
    }
  }

  const userDisplayName = user.name || user.email || `用户 #${user.id}`;

  function renderNavGroup(title: string, items: NavEntry[]) {
    return (
      <div className="space-y-1">
        <div className="px-3 pb-1 text-xs font-semibold tracking-wider text-muted-foreground">
          {title}
        </div>
        {items.map((item) => {
          const Icon = item.icon;
          return (
            <NavLink
              key={item.to}
              to={item.to}
              onClick={() => setMobileMenuOpen(false)}
              className={({ isActive }) =>
                cn(
                  'group flex items-center justify-between gap-2 rounded-lg px-3 py-2 text-sm font-medium transition-all focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink',
                  isActive
                    ? 'hl-swipe-yellow font-semibold text-ink'
                    : item.locked
                      ? 'text-muted-foreground hover:bg-paper-warm hover:text-ink'
                      : 'text-ink-secondary hover:bg-paper-warm hover:text-ink',
                )
              }
            >
              {({ isActive }) => (
                <>
                  <span className="flex items-center gap-2.5">
                    <Icon
                      className={cn(
                        'size-4 shrink-0 transition-colors',
                        isActive ? 'text-ink' : 'text-ink-secondary group-hover:text-ink',
                      )}
                    />
                    {item.label}
                  </span>
                  {item.locked && (
                    <Tooltip>
                      <TooltipTrigger asChild>
                        <span
                          aria-label="仅管理员可操作"
                          className="inline-flex size-5 items-center justify-center rounded text-muted-foreground"
                        >
                          <Lock className="size-3.5" />
                        </span>
                      </TooltipTrigger>
                      <TooltipContent side="right">仅所有者与管理员可管理此项</TooltipContent>
                    </Tooltip>
                  )}
                </>
              )}
            </NavLink>
          );
        })}
      </div>
    );
  }

  function renderOrgMenuContent(align: 'start' | 'end' = 'start') {
    return (
      <DropdownMenuContent align={align} className="w-60">
        <DropdownMenuLabel>切换组织工作区</DropdownMenuLabel>
        {organizations.map((item) => (
          <DropdownMenuItem
            key={item.id}
            onSelect={() => handleSwitchOrg(item.id)}
            className="justify-between gap-2 py-2"
          >
            <span className="flex min-w-0 items-center gap-2">
              <StampAvatar seed={`org-${item.id}-${item.name}`} label={item.name} size="sm" />
              <span className="truncate font-medium text-ink" title={item.name}>
                {item.name}
              </span>
            </span>
            <span className="flex shrink-0 items-center gap-1.5">
              <span className="text-xs text-muted-foreground">{ROLE_LABELS[item.role]}</span>
              {item.id === org.id && <Check className="size-3.5 text-ink" />}
            </span>
          </DropdownMenuItem>
        ))}
        {canCreateOrg && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuItem onSelect={() => setCreateOrgOpen(true)} className="font-medium">
              <Plus className="size-4" />
              新建组织
            </DropdownMenuItem>
          </>
        )}
      </DropdownMenuContent>
    );
  }

  const sidebarContent = (
    <div className="flex h-full flex-col bg-paper">
      <div className="flex h-16 items-center px-4">
        <BrandLogo />
      </div>

      {/* 组织切换器 */}
      <div className="px-3 pb-4">
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <button
              type="button"
              className="flex w-full items-center gap-2.5 rounded-xl border-[1.25px] border-ink bg-card px-2.5 py-2 text-left ink-shadow-sm transition-all hover:bg-paper-warm/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink cursor-pointer"
            >
              <StampAvatar seed={`org-${org.id}-${org.name}`} label={org.name} size="sm" />
              <div className="min-w-0 flex-1">
                <div className="truncate text-sm font-semibold text-ink" title={org.name}>
                  {org.name}
                </div>
                <div className="text-xs font-medium text-muted-foreground">
                  {ROLE_LABELS[org.role]}
                </div>
              </div>
              <ChevronsUpDown className="size-3.5 shrink-0 text-ink-secondary" />
            </button>
          </DropdownMenuTrigger>
          {renderOrgMenuContent('start')}
        </DropdownMenu>
      </div>

      <nav aria-label="主导航" className="flex-1 space-y-5 overflow-y-auto px-3">
        {renderNavGroup('核心', coreNav)}
        {renderNavGroup('组织与集成', governanceNav)}
      </nav>

      {/* 月度短链配额：Ori 折羽纸票根进度卡 */}
      <div className="px-3 pb-2.5">
        <div className="rounded-xl border-[1.25px] border-ink bg-card p-3 ink-shadow-sm">
          <div className="flex items-center justify-between gap-2 border-b border-dashed border-ink/35 pb-2">
            <span className="flex items-center gap-1.5 text-xs font-semibold text-ink">
              <svg viewBox="0 0 20 20" className="size-3.5 shrink-0" fill="none" aria-hidden="true">
                <path
                  d="M17.5 3.5L2.5 9.8L8.2 12.2L10.4 17.5L17.5 3.5Z"
                  fill="#FEF08A"
                  stroke="#1F1E1B"
                  strokeWidth="1.5"
                  strokeLinejoin="round"
                />
                <path
                  d="M17.5 3.5L8.2 12.2"
                  stroke="#1F1E1B"
                  strokeWidth="1.3"
                  strokeLinecap="round"
                />
              </svg>
              本月配额
            </span>
            <span
              className={cn(
                'inline-flex items-center rounded border px-1.5 py-0.5 font-mono text-xs font-bold tabular-nums leading-none',
                quotaDisabled || quotaExceeded
                  ? 'border-stamp-red/80 bg-red-100 text-stamp-red'
                  : quotaNearLimit
                    ? 'border-ink/75 bg-hl-peach/75 text-amber-900'
                    : 'border-ink/75 bg-hl-mint/65 text-ink',
              )}
            >
              {quotaDisabled ? '未开放' : quotaExceeded ? '已满' : `${quotaPct}%`}
            </span>
          </div>

          <div className="pt-2">
            <div className="flex items-baseline justify-between font-mono tabular-nums">
              <span
                className={cn(
                  'text-sm font-bold',
                  quotaDisabled || quotaExceeded
                    ? 'text-stamp-red'
                    : quotaNearLimit
                      ? 'text-amber-800'
                      : 'text-ink',
                )}
              >
                {formatNumber(org.link_usage)}
              </span>
              <span className="text-xs text-muted-foreground">
                / {formatNumber(org.link_quota)} 条
              </span>
            </div>
            <div className="mt-1.5 h-2.5 overflow-hidden rounded-full border-[1.25px] border-ink bg-paper-warm">
              <div
                className={cn(
                  'h-full transition-all',
                  quotaDisabled || quotaExceeded
                    ? 'hachure-red'
                    : quotaNearLimit
                      ? 'hachure-amber'
                      : 'hachure-mint',
                )}
                style={{ width: `${quotaPct}%` }}
              />
            </div>
            <p
              className={cn(
                'mt-1.5 text-xs leading-snug',
                quotaDisabled || quotaExceeded
                  ? 'text-stamp-red'
                  : quotaNearLimit
                    ? 'text-amber-800'
                    : 'text-muted-foreground',
              )}
            >
              {quotaCaption}
            </p>
          </div>
        </div>
      </div>

      {/* 底部当前登录账号：统一使用下拉菜单隔离「账号设置」与「退出登录」，避免窄图标误触登出 */}
      <div className="p-3 pt-1">
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <button
              type="button"
              aria-label={`账号菜单：${userDisplayName}`}
              className={cn(
                'flex w-full cursor-pointer items-center gap-2.5 rounded-xl border-[1.25px] bg-card/90 px-2.5 py-2 text-left transition-colors hover:border-ink hover:bg-paper-warm/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink',
                isAccountSettingsRoute ? 'border-ink bg-hl-yellow/25' : 'border-border-soft',
              )}
            >
              <StampAvatar
                seed={user.email || `user-${user.id}`}
                label={userDisplayName}
                size="sm"
              />
              <div className="min-w-0 flex-1">
                <div className="truncate text-xs font-semibold text-ink" title={userDisplayName}>
                  {userDisplayName}
                </div>
                {user.email && user.name && (
                  <div className="truncate text-xs text-muted-foreground" title={user.email}>
                    {user.email}
                  </div>
                )}
              </div>
              <ChevronsUpDown className="size-3.5 shrink-0 text-ink-secondary" />
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent side="top" align="start" className="w-56">
            <DropdownMenuLabel className="space-y-0.5">
              <div className="truncate text-xs font-semibold text-ink" title={userDisplayName}>
                {userDisplayName}
              </div>
              {user.email && user.name && (
                <div
                  className="truncate font-mono text-xs font-normal text-muted-foreground"
                  title={user.email}
                >
                  {user.email}
                </div>
              )}
            </DropdownMenuLabel>
            <DropdownMenuSeparator />
            <DropdownMenuItem
              onSelect={() => {
                setMobileMenuOpen(false);
                void navigate(routes.accountSettings());
              }}
            >
              <Settings className="size-4 text-ink-secondary" />
              账号设置
            </DropdownMenuItem>
            <DropdownMenuSeparator />
            <DropdownMenuItem
              disabled={logout.isPending}
              onSelect={() => {
                setMobileMenuOpen(false);
                void handleLogout();
              }}
              className="text-stamp-red focus:bg-red-50 focus:text-stamp-red"
            >
              <LogOut className="size-4" />
              {logout.isPending ? '退出中…' : '退出登录'}
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
    </div>
  );

  return (
    <div className="flex min-h-screen bg-paper">
      <a
        href="#main-content"
        className="sr-only focus:not-sr-only focus:fixed focus:left-4 focus:top-4 focus:z-50 focus:rounded-lg focus:border-[1.5px] focus:border-ink focus:bg-hl-yellow focus:px-3 focus:py-2 focus:text-xs focus:font-semibold focus:text-ink ink-shadow-sm"
      >
        跳至主内容
      </a>

      <aside className="hidden w-56 shrink-0 border-r-[1.25px] border-ink/80 md:block lg:w-60">
        <div className="sticky top-0 h-screen">{sidebarContent}</div>
      </aside>

      {/* 移动端导航抽屉：使用 Radix Sheet 完整支持 ESC、焦点锁与防滚动 */}
      <Sheet open={mobileMenuOpen} onOpenChange={setMobileMenuOpen}>
        <SheetContent side="left" className="p-0">
          <SheetTitle className="sr-only">工作区导航</SheetTitle>
          <SheetDescription className="sr-only">切换组织与访问工作台功能模块</SheetDescription>
          {sidebarContent}
        </SheetContent>
      </Sheet>

      <div className="flex min-w-0 flex-1 flex-col">
        <header className="sticky top-0 z-30 flex h-14 items-center justify-between gap-2 border-b border-border-soft bg-paper/95 px-3.5 backdrop-blur-xs md:hidden">
          <div className="flex min-w-0 items-center gap-2.5">
            <button
              type="button"
              aria-label="打开菜单"
              className="inline-flex size-8 shrink-0 items-center justify-center rounded-lg border-[1.25px] border-ink/60 bg-card text-ink hover:bg-paper-warm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink cursor-pointer"
              onClick={() => setMobileMenuOpen(true)}
            >
              <Menu className="size-4" />
            </button>
            <BrandLogo size="sm" />
          </div>

          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <button
                type="button"
                aria-label={`当前组织 ${org.name}，点击切换`}
                className="flex max-w-[165px] items-center gap-1.5 rounded-xl border-[1.25px] border-ink/75 bg-card px-2 py-1 text-left transition-colors hover:bg-paper-warm/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink cursor-pointer"
              >
                <StampAvatar seed={`org-${org.id}-${org.name}`} label={org.name} size="sm" />
                <span className="min-w-0 truncate text-xs font-semibold text-ink" title={org.name}>
                  {org.name}
                </span>
                <ChevronsUpDown className="size-3 shrink-0 text-ink-secondary" />
              </button>
            </DropdownMenuTrigger>
            {renderOrgMenuContent('end')}
          </DropdownMenu>
        </header>

        <main
          id="main-content"
          tabIndex={-1}
          className="mx-auto w-full max-w-5xl flex-1 px-4 py-7 outline-none sm:px-8 lg:px-10"
        >
          {demoModeEnabled && isDemoUser && (
            <DemoModeBanner className="mb-4" allowedHosts={demoAllowedHosts} />
          )}
          <RateLimitBanner className="mb-4" />
          <ErrorBoundary variant="section" resetKey={location.pathname}>
            <Suspense
              fallback={
                <div className="space-y-3 py-4" aria-label="正在加载页面内容">
                  <Skeleton className="h-9 w-48 rounded-xl" />
                  <Skeleton className="h-24 w-full rounded-2xl" />
                  <Skeleton className="h-24 w-full rounded-2xl" />
                </div>
              }
            >
              {children}
            </Suspense>
          </ErrorBoundary>
        </main>
      </div>

      <CreateOrgDialog
        open={createOrgOpen}
        onOpenChange={setCreateOrgOpen}
        onCreated={(created) => {
          void navigate(routes.orgLinks(created.id));
        }}
      />
    </div>
  );
}

export function ConsoleLayout() {
  const { user, org, organizations } = useCurrentOrg();
  return (
    <ConsoleShell user={user} org={org} organizations={organizations} subscribeEvents>
      <Outlet key={org.id} />
    </ConsoleShell>
  );
}

export function UserConsoleLayout({
  user,
  org,
  organizations,
}: {
  user: UserSummary;
  org: OrgMembership;
  organizations: OrgMembership[];
}) {
  return (
    <ConsoleShell user={user} org={org} organizations={organizations} subscribeEvents={false}>
      <Outlet />
    </ConsoleShell>
  );
}
