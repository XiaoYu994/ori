import { useEffect, useRef } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { LogOut } from 'lucide-react';
import { Link, Navigate, Outlet, useLocation, useNavigate, useParams } from 'react-router';
import { toast } from 'sonner';
import { BrandLogo } from '@/components/BrandLogo';
import { ErrorAlert } from '@/components/ErrorAlert';
import { ErrorBoundary } from '@/components/ErrorBoundary';
import { RateLimitBanner } from '@/components/RateLimitBanner';
import { Button } from '@/components/ui/button';
import { Skeleton } from '@/components/ui/skeleton';
import {
  authKeys,
  clearAuthenticatedQueries,
  isMeUnauthenticatedError,
  useLogout,
  useMe,
} from '@/features/auth/api';
import { getErrorMessage, setUnauthorizedHandler } from '@/lib/api-client';
import { subscribeAuthLogout, subscribeAuthSessionChanged } from '@/lib/auth-broadcast';
import { getLastOrgId, setLastOrgId } from '@/lib/last-org';
import { ConsoleLayout, UserConsoleLayout } from './ConsoleLayout';
import { OrgContext } from './org-context';
import { routes } from './routes';

function FullPageLoading() {
  return (
    <div className="flex min-h-screen bg-paper">
      <aside className="hidden w-56 shrink-0 border-r-[1.25px] border-border-soft p-4 md:flex md:flex-col md:justify-between lg:w-60">
        <div className="space-y-4">
          <Skeleton className="h-8 w-28" />
          <Skeleton className="h-12 w-full rounded-xl" />
          <div className="space-y-2 pt-3">
            <Skeleton className="h-9 w-full rounded-lg" />
            <Skeleton className="h-9 w-full rounded-lg" />
            <Skeleton className="h-9 w-full rounded-lg" />
          </div>
        </div>
        <div className="space-y-3">
          <Skeleton className="h-16 w-full rounded-xl" />
          <Skeleton className="h-11 w-full rounded-xl" />
        </div>
      </aside>
      <main className="mx-auto w-full max-w-5xl space-y-5 px-4 py-8 sm:px-8 lg:px-10">
        <Skeleton className="h-9 w-44" />
        <Skeleton className="h-14 w-full rounded-xl" />
        <div className="space-y-3 pt-2">
          <Skeleton className="h-20 w-full rounded-xl" />
          <Skeleton className="h-20 w-full rounded-xl" />
          <Skeleton className="h-20 w-full rounded-xl" />
        </div>
      </main>
    </div>
  );
}

// 根路径 `/`：根据会话与组织归属自动跳转到登录、建组织引导或上次访问的组织。
export function RootRedirect() {
  const meQuery = useMe();

  if (meQuery.isPending) return <FullPageLoading />;

  if (meQuery.isError && !meQuery.data) {
    if (isMeUnauthenticatedError(meQuery.error)) {
      return <Navigate to={routes.login()} replace />;
    }
    return (
      <div className="flex min-h-screen items-center justify-center bg-paper p-6">
        <ErrorAlert
          className="w-full max-w-md"
          message={`工作台暂时无法连接：${getErrorMessage(meQuery.error)}`}
          error={meQuery.error}
          onRetry={() => void meQuery.refetch()}
        />
      </div>
    );
  }

  const firstOrg = meQuery.data.organizations[0];
  if (!firstOrg) {
    return <Navigate to={routes.onboarding()} replace />;
  }

  const lastId = getLastOrgId();
  const target = meQuery.data.organizations.find((o) => o.id === lastId) ?? firstOrg;
  return <Navigate to={routes.orgLinks(target.id)} replace />;
}

function useUserSessionEffects(returnTo: string, userId?: number) {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const handling401Ref = useRef(false);
  const prevUserIdRef = useRef<number | undefined>(undefined);

  // 跨标签页静默切换账号后（例如演示角色切换或他页重新登录），立即清除旧账号的全部业务缓存并重置最近组织。
  useEffect(() => {
    if (userId === undefined) return;
    if (prevUserIdRef.current !== undefined && prevUserIdRef.current !== userId) {
      setLastOrgId(null);
      clearAuthenticatedQueries(queryClient, { preserveMe: true });
    }
    prevUserIdRef.current = userId;
  }, [queryClient, userId]);

  useEffect(() => {
    setUnauthorizedHandler(() => {
      if (handling401Ref.current) return;
      handling401Ref.current = true;
      queryClient.clear();
      toast.error('登录状态已过期，请重新登录');
      void navigate(routes.login(returnTo), { replace: true });
    });
    return () => {
      setUnauthorizedHandler(null);
    };
  }, [navigate, queryClient, returnTo]);

  useEffect(() => {
    return subscribeAuthLogout(() => {
      if (handling401Ref.current) return;
      handling401Ref.current = true;
      queryClient.clear();
      toast.info('账号已在其他标签页退出登录');
      void navigate(routes.login(returnTo), { replace: true });
    });
  }, [navigate, queryClient, returnTo]);

  useEffect(() => {
    return subscribeAuthSessionChanged(() => {
      void queryClient.invalidateQueries({ queryKey: authKeys.me });
    });
  }, [queryClient]);
}

/*
  UserRouteGuard 保护无需 X-Org-ID 的纯用户级页面（如 /settings/account）：
  1. 校验登录会话（未登录带 return_to 跳登录）；
  2. 注册全局 401 监听与跨标签页登出订阅；
  3. 已有组织时复用 ConsoleLayout 侧边栏主壳层保持一致体验，无组织时回退极简顶栏壳层。
*/
export function UserRouteGuard() {
  const location = useLocation();
  const navigate = useNavigate();
  const returnTo = location.pathname + location.search;
  const meQuery = useMe();
  const logout = useLogout();

  useUserSessionEffects(returnTo, meQuery.data?.user.id);

  if (meQuery.isPending) return <FullPageLoading />;

  if (meQuery.isError && !meQuery.data) {
    if (isMeUnauthenticatedError(meQuery.error)) {
      return <Navigate to={routes.login(returnTo)} replace />;
    }
    return (
      <div className="flex min-h-screen items-center justify-center bg-paper p-6">
        <ErrorAlert
          className="w-full max-w-md"
          message={`加载会话失败：${getErrorMessage(meQuery.error)}`}
          error={meQuery.error}
          onRetry={() => void meQuery.refetch()}
        />
      </div>
    );
  }

  const { user, organizations } = meQuery.data;
  if (organizations.length > 0) {
    const lastId = getLastOrgId();
    const preferredOrg = organizations.find((o) => o.id === lastId) ?? organizations[0];
    if (preferredOrg) {
      return (
        <UserConsoleLayout
          key={user.id}
          user={user}
          org={preferredOrg}
          organizations={organizations}
        />
      );
    }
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

  return (
    <div className="min-h-screen bg-paper">
      <header className="sticky top-0 z-30 border-b-[1.25px] border-ink/80 bg-paper/95 backdrop-blur-xs">
        <div className="mx-auto flex h-16 max-w-4xl items-center justify-between gap-3 px-4 sm:px-8">
          <BrandLogo />
          <div className="flex items-center gap-2">
            <Link
              to={routes.onboarding()}
              className="inline-flex h-8 items-center justify-center rounded-lg border-[1.25px] border-ink/85 bg-card px-3 text-xs font-medium text-ink transition-colors hover:border-ink hover:bg-paper-warm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink"
            >
              返回引导页
            </Link>
            <Button
              variant="ghost"
              size="sm"
              disabled={logout.isPending}
              onClick={() => void handleLogout()}
            >
              <LogOut className="size-3.5" />
              {logout.isPending ? '退出中…' : '退出登录'}
            </Button>
          </div>
        </div>
      </header>
      <main
        id="main-content"
        tabIndex={-1}
        className="mx-auto max-w-3xl px-4 py-8 outline-none sm:px-8"
      >
        <RateLimitBanner className="mb-4" />
        <ErrorBoundary variant="section" resetKey={`${user.id}:${location.pathname}`}>
          <Outlet key={user.id} />
        </ErrorBoundary>
      </main>
    </div>
  );
}

/*
  OrgRouteGuard 保护所有 /orgs/:orgId/* 路由：
  1. 校验登录会话（未登录带 return_to 跳登录）；
  2. 注册全局 401 监听与跨标签页登出订阅：会话过期或他页登出时清缓存并跳回登录页；
  3. 校验 :orgId 属于当前用户成员列表，并通过 OrgContext 向下传递组织与配额信息。
*/
export function OrgRouteGuard() {
  const { orgId: rawOrgId } = useParams();
  const location = useLocation();
  const returnTo = location.pathname + location.search;
  const meQuery = useMe();

  const parsedOrgId = Number(rawOrgId);
  const activeOrg = meQuery.data?.organizations.find((o) => o.id === parsedOrgId) ?? null;

  useEffect(() => {
    if (activeOrg) {
      setLastOrgId(activeOrg.id);
    }
  }, [activeOrg]);

  useUserSessionEffects(returnTo, meQuery.data?.user.id);

  if (meQuery.isPending) return <FullPageLoading />;

  if (meQuery.isError && !meQuery.data) {
    if (isMeUnauthenticatedError(meQuery.error)) {
      return <Navigate to={routes.login(returnTo)} replace />;
    }
    return (
      <div className="flex min-h-screen items-center justify-center bg-paper p-6">
        <ErrorAlert
          className="w-full max-w-md"
          message={`加载会话失败：${getErrorMessage(meQuery.error)}`}
          error={meQuery.error}
          onRetry={() => void meQuery.refetch()}
        />
      </div>
    );
  }

  const { user, organizations } = meQuery.data;
  const firstOrg = organizations[0];
  if (!firstOrg) {
    return <Navigate to={routes.onboarding()} replace />;
  }

  if (!activeOrg) {
    return <Navigate to={routes.orgLinks(firstOrg.id)} replace />;
  }

  return (
    <OrgContext.Provider value={{ user, org: activeOrg, organizations }}>
      <ConsoleLayout key={user.id} />
    </OrgContext.Provider>
  );
}
