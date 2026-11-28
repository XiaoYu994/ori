import { useEffect, useRef } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Navigate, Outlet, useLocation, useNavigate, useParams } from 'react-router';
import { toast } from 'sonner';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Skeleton } from '@/components/ui/skeleton';
import { isMeUnauthenticatedError, useMe } from '@/features/auth/api';
import { getErrorMessage, setUnauthorizedHandler } from '@/lib/api-client';
import { subscribeAuthLogout } from '@/lib/auth-broadcast';
import { getLastOrgId, setLastOrgId } from '@/lib/last-org';
import { ConsoleLayout } from './ConsoleLayout';
import { OrgContext } from './org-context';
import { routes } from './routes';

function FullPageLoading() {
  return (
    <div className="flex min-h-screen bg-paper">
      <aside className="hidden w-56 shrink-0 border-r-[1.25px] border-border-soft p-4 lg:flex lg:flex-col lg:justify-between">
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

function useUserSessionEffects(returnTo: string) {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const handling401Ref = useRef(false);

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
}

/*
  UserRouteGuard 保护无需 X-Org-ID 的纯用户级页面（如 /settings/account）：
  1. 校验登录会话（未登录带 return_to 跳登录）；
  2. 注册全局 401 监听与跨标签页登出订阅；
  3. 即使当前账号尚未加入任何组织也正常放行，5xx 时提供可重试的 ErrorAlert。
*/
export function UserRouteGuard() {
  const location = useLocation();
  const returnTo = location.pathname + location.search;
  const meQuery = useMe();

  useUserSessionEffects(returnTo);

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

  return <Outlet />;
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

  useUserSessionEffects(returnTo);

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
      <ConsoleLayout />
    </OrgContext.Provider>
  );
}
