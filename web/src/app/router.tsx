import { type ComponentType, lazy, Suspense } from 'react';
import { Navigate, Route, Routes } from 'react-router';
import { Skeleton } from '@/components/ui/skeleton';
import { isChunkLoadError, reloadOnceForChunkError } from '@/lib/chunk-reload';
import { OrgRouteGuard, RootRedirect, UserRouteGuard } from './AuthGuard';
import { ROUTE_PATTERNS } from './routes';

function lazyPage<TModule, TProps>(
  loader: () => Promise<TModule>,
  pick: (mod: TModule) => ComponentType<TProps>,
) {
  return lazy(async () => {
    try {
      const mod = await loader();
      return { default: pick(mod) };
    } catch (err) {
      if (isChunkLoadError(err) && reloadOnceForChunkError()) {
        // 触发单次整页刷新，保持 pending 以避免闪烁旧错误卡片。
        return new Promise<{ default: ComponentType<TProps> }>(() => {});
      }
      throw err;
    }
  });
}

const AccountSettingsPage = lazyPage(
  () => import('@/features/account/AccountSettingsPage'),
  (m) => m.AccountSettingsPage,
);
const APIKeysPage = lazyPage(
  () => import('@/features/api-keys/APIKeysPage'),
  (m) => m.APIKeysPage,
);
const AuditLogsPage = lazyPage(
  () => import('@/features/audit/AuditLogsPage'),
  (m) => m.AuditLogsPage,
);
const LoginPage = lazyPage(
  () => import('@/features/auth/LoginPage'),
  (m) => m.LoginPage,
);
const LinkStatsPage = lazyPage(
  () => import('@/features/links/LinkStatsPage'),
  (m) => m.LinkStatsPage,
);
const LinksPage = lazyPage(
  () => import('@/features/links/LinksPage'),
  (m) => m.LinksPage,
);
const OverviewPage = lazyPage(
  () => import('@/features/overview/OverviewPage'),
  (m) => m.OverviewPage,
);
const AcceptInvitationPage = lazyPage(
  () => import('@/features/members/AcceptInvitationPage'),
  (m) => m.AcceptInvitationPage,
);
const MembersPage = lazyPage(
  () => import('@/features/members/MembersPage'),
  (m) => m.MembersPage,
);
const OnboardingPage = lazyPage(
  () => import('@/features/orgs/OnboardingPage'),
  (m) => m.OnboardingPage,
);
const NotFoundPage = lazyPage(
  () => import('./NotFoundPage'),
  (m) => m.NotFoundPage,
);
const WebhooksPage = lazyPage(
  () => import('@/features/webhooks/WebhooksPage'),
  (m) => m.WebhooksPage,
);
const DomainsPage = lazyPage(
  () => import('@/features/domains/DomainsPage'),
  (m) => m.DomainsPage,
);
const OrgSettingsPage = lazyPage(
  () => import('@/features/orgs/OrgSettingsPage'),
  (m) => m.OrgSettingsPage,
);

function RouteLoadingFallback() {
  return (
    <div className="mx-auto flex min-h-[50vh] w-full max-w-4xl flex-col justify-center gap-3 p-6">
      <Skeleton className="h-8 w-44 rounded-xl" />
      <Skeleton className="h-24 w-full rounded-2xl" />
      <Skeleton className="h-24 w-full rounded-2xl" />
    </div>
  );
}

export function AppRouter() {
  return (
    <Suspense fallback={<RouteLoadingFallback />}>
      <Routes>
        <Route path={ROUTE_PATTERNS.root} element={<RootRedirect />} />
        <Route path={ROUTE_PATTERNS.login} element={<LoginPage />} />
        <Route path={ROUTE_PATTERNS.onboarding} element={<OnboardingPage />} />
        <Route path={ROUTE_PATTERNS.invitationAccept} element={<AcceptInvitationPage />} />

        <Route element={<UserRouteGuard />}>
          <Route path={ROUTE_PATTERNS.accountSettings} element={<AccountSettingsPage />} />
        </Route>

        <Route path={ROUTE_PATTERNS.orgRoot} element={<OrgRouteGuard />}>
          <Route index element={<Navigate to="links" replace />} />
          <Route path="overview" element={<OverviewPage />} />
          <Route path="links" element={<LinksPage />} />
          <Route path="links/:code" element={<LinkStatsPage />} />
          <Route path="domains" element={<DomainsPage />} />
          <Route path="members" element={<MembersPage />} />
          <Route path="api-keys" element={<APIKeysPage />} />
          <Route path="webhooks" element={<WebhooksPage />} />
          <Route path="audit-logs" element={<AuditLogsPage />} />
          <Route path="settings" element={<OrgSettingsPage />} />
          <Route path="*" element={<NotFoundPage embedded />} />
        </Route>

        <Route path="*" element={<NotFoundPage />} />
      </Routes>
    </Suspense>
  );
}
