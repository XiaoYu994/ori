import { useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  ArrowRight,
  CheckCircle2,
  Clock,
  LogIn,
  RefreshCw,
  ShieldAlert,
  UserCheck,
} from 'lucide-react';
import { Link, useNavigate, useSearchParams } from 'react-router';
import { toast } from 'sonner';
import { routes } from '@/app/routes';
import { BrandLogo } from '@/components/BrandLogo';
import { CourierCat } from '@/components/CourierCat';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Skeleton } from '@/components/ui/skeleton';
import { authKeys, isMeUnauthenticatedError, useLogout, useMe } from '@/features/auth/api';
import { ROLE_LABELS } from '@/features/auth/permissions';
import { APIError, getErrorMessage } from '@/lib/api-client';
import { formatDateTime } from '@/lib/format';
import { type FormError, formErrorFrom } from '@/lib/form-helpers';
import { useDocumentTitle } from '@/lib/use-document-title';
import { useAcceptInvitation, useInvitationPreview } from './api';

export function AcceptInvitationPage() {
  useDocumentTitle('接受组织邀请');
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [searchParams] = useSearchParams();
  const token = searchParams.get('token')?.trim() ?? '';

  const previewQuery = useInvitationPreview(token);
  const meQuery = useMe();
  const acceptInvitation = useAcceptInvitation();
  const logout = useLogout();
  const [acceptError, setAcceptError] = useState<FormError | null>(null);

  const isNotFound =
    previewQuery.isError &&
    previewQuery.error instanceof APIError &&
    previewQuery.error.status === 404;

  const isSessionUnauthenticated = meQuery.isError && isMeUnauthenticatedError(meQuery.error);

  async function handleAccept() {
    if (!token) return;
    setAcceptError(null);
    try {
      const res = await acceptInvitation.mutateAsync(token);
      toast.success(
        res.already_member
          ? `你已是「${res.organization_name}」成员`
          : `已加入组织「${res.organization_name}」`,
      );
      void navigate(routes.orgLinks(res.organization_id), { replace: true });
    } catch (err) {
      if (err instanceof APIError && err.status === 401) {
        // 清掉陈旧 /me 缓存，避免 TanStack Query v5 在 401 刷新失败后继续保留旧 data 导致页面卡在已登录态。
        queryClient.removeQueries({ queryKey: authKeys.me });
      }
      setAcceptError(formErrorFrom(err));
    }
  }

  async function handleSwitchAccount() {
    try {
      await logout.mutateAsync();
      void navigate(routes.login(routes.invitationAccept(token)), { replace: true });
    } catch (err) {
      toast.error(getErrorMessage(err));
    }
  }

  const preview = previewQuery.data;
  const user = isSessionUnauthenticated ? undefined : meQuery.data?.user;
  const accountDisplay = user ? user.name || user.email || `用户 #${user.id}` : '';

  return (
    <div className="flex min-h-screen flex-col items-center justify-center bg-paper-dots px-4 py-12">
      <div className="w-full max-w-md space-y-5">
        <div className="flex items-center justify-between">
          <BrandLogo />
          <Link
            to={routes.root()}
            className="text-xs font-medium text-ink-secondary underline-offset-4 hover:text-ink hover:underline"
          >
            返回工作台
          </Link>
        </div>

        {!token ? (
          <Card className="border-[1.5px] border-ink ink-shadow">
            <CardHeader className="space-y-2">
              <div className="flex items-center gap-3">
                <CourierCat pose="empty" className="size-14 shrink-0" />
                <div>
                  <CardTitle className="text-lg">邀请链接不完整</CardTitle>
                  <CardDescription>
                    当前链接缺少邀请令牌参数，请向组织管理员确认完整的邀请地址。
                  </CardDescription>
                </div>
              </div>
            </CardHeader>
            <CardContent>
              <Button
                variant="outline"
                className="w-full"
                onClick={() => void navigate(routes.root())}
              >
                返回首页
              </Button>
            </CardContent>
          </Card>
        ) : previewQuery.isPending ? (
          <Card className="border-[1.5px] border-ink ink-shadow" aria-label="正在加载邀请信息">
            <CardHeader className="space-y-3">
              <Skeleton className="h-5 w-28" />
              <Skeleton className="h-7 w-52" />
              <Skeleton className="h-4 w-full" />
            </CardHeader>
            <CardContent className="space-y-3">
              <Skeleton className="h-20 w-full rounded-xl" />
              <Skeleton className="h-10 w-full rounded-lg" />
            </CardContent>
          </Card>
        ) : isNotFound ? (
          <Card className="border-[1.5px] border-ink ink-shadow">
            <CardHeader className="space-y-2">
              <div className="flex items-center gap-3">
                <CourierCat pose="empty" className="size-14 shrink-0" />
                <div className="space-y-1">
                  <CardTitle className="text-lg">该邀请链接无效或已失效</CardTitle>
                  <CardDescription>
                    链接可能已被使用、已被管理员撤销、已被新邀请取代，或地址拼写有误。
                  </CardDescription>
                </div>
              </div>
            </CardHeader>
            <CardContent className="flex flex-col gap-2.5 sm:flex-row">
              {user ? (
                <Button
                  variant="highlight"
                  className="w-full"
                  onClick={() => void navigate(routes.root())}
                >
                  返回首页
                </Button>
              ) : (
                <>
                  <Button
                    variant="outline"
                    className="flex-1"
                    onClick={() => void navigate(routes.root())}
                  >
                    返回首页
                  </Button>
                  <Button
                    variant="highlight"
                    className="flex-1"
                    onClick={() => void navigate(routes.login())}
                  >
                    前往登录
                  </Button>
                </>
              )}
            </CardContent>
          </Card>
        ) : previewQuery.isError ? (
          <ErrorAlert
            message={`加载邀请信息失败：${getErrorMessage(previewQuery.error)}`}
            error={previewQuery.error}
            onRetry={() => void previewQuery.refetch()}
          />
        ) : preview?.already_accepted_by_me && preview.organization_id ? (
          <Card className="border-[1.5px] border-ink ink-shadow">
            <CardHeader className="space-y-2 pb-3">
              <div className="flex items-center justify-between gap-2">
                <div className="space-y-1.5">
                  <span className="hl-swipe-yellow inline-flex items-center gap-1.5 px-2 py-0.5 text-xs font-semibold text-ink">
                    <CheckCircle2 className="size-3.5" />
                    已加入组织
                  </span>
                  <CardTitle className="text-xl">{preview.organization_name}</CardTitle>
                </div>
                <CourierCat pose="success" className="size-16 shrink-0" />
              </div>
              <CardDescription>
                你已成功加入该组织，当前角色为{' '}
                <strong className="font-semibold text-ink">{ROLE_LABELS[preview.role]}</strong>。
              </CardDescription>
            </CardHeader>
            <CardContent>
              <Button
                variant="highlight"
                className="w-full"
                onClick={() => {
                  const orgId = preview.organization_id;
                  if (orgId) {
                    void navigate(routes.orgLinks(orgId), { replace: true });
                  }
                }}
              >
                进入工作台
                <ArrowRight className="size-4" />
              </Button>
            </CardContent>
          </Card>
        ) : preview?.expired ? (
          <Card className="border-[1.5px] border-ink ink-shadow">
            <CardHeader className="space-y-2 pb-3">
              <div className="flex items-center gap-3">
                <CourierCat pose="empty" className="size-14 shrink-0" />
                <div className="space-y-1">
                  <Badge variant="warning" className="w-fit text-xs">
                    <Clock className="mr-1 size-3" />
                    邀请已过期
                  </Badge>
                  <CardTitle className="text-lg">
                    加入「{preview.organization_name}」的邀请已过期
                  </CardTitle>
                </div>
              </div>
              <CardDescription>
                {preview.expires_at
                  ? `该邀请已于 ${formatDateTime(preview.expires_at)} 失效，请联系组织管理员重新发起邀请。`
                  : '该邀请已过有效期，请联系组织管理员重新发起邀请。'}
              </CardDescription>
            </CardHeader>
            <CardContent>
              <Button
                variant="outline"
                className="w-full"
                onClick={() => void navigate(routes.root())}
              >
                返回工作台
              </Button>
            </CardContent>
          </Card>
        ) : preview ? (
          <Card className="border-[1.5px] border-ink ink-shadow">
            <CardHeader className="space-y-2 pb-3">
              <div className="flex items-center justify-between gap-2">
                <div className="space-y-1.5">
                  <span className="hl-swipe-yellow inline-block px-2 py-0.5 text-xs font-semibold text-ink">
                    组织邀请
                  </span>
                  <CardTitle className="text-xl">加入「{preview.organization_name}」</CardTitle>
                </div>
                <CourierCat pose="success" className="size-16 shrink-0" />
              </div>
              <CardDescription>确认接受邀请后即可立即访问该组织的短链与协作空间。</CardDescription>
            </CardHeader>

            <CardContent className="space-y-4">
              <div className="space-y-2 rounded-xl border-[1.25px] border-ink/75 bg-paper-warm/55 px-3.5 py-3 text-xs">
                <div className="flex items-center justify-between gap-2">
                  <span className="text-muted-foreground">授予角色</span>
                  <Badge variant="outline" className="text-xs">
                    {ROLE_LABELS[preview.role]}
                  </Badge>
                </div>
                <div className="flex items-center justify-between gap-2">
                  <span className="text-muted-foreground">接受方式</span>
                  {preview.requires_email ? (
                    <span className="font-mono font-medium text-ink">
                      需已验证邮箱 {preview.masked_email}
                    </span>
                  ) : (
                    <span className="font-medium text-ink">不限邮箱（全登录方式通用）</span>
                  )}
                </div>
                {preview.expires_at && (
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-muted-foreground">有效期至</span>
                    <span className="font-mono text-ink">{formatDateTime(preview.expires_at)}</span>
                  </div>
                )}
              </div>

              {meQuery.isPending ? (
                <div className="space-y-2" aria-label="正在检查登录状态">
                  <Skeleton className="h-9 w-full rounded-lg" />
                </div>
              ) : meQuery.isError && !isSessionUnauthenticated ? (
                <ErrorAlert
                  compact
                  message={`检查登录状态失败：${getErrorMessage(meQuery.error)}`}
                  error={meQuery.error}
                  onRetry={() => void meQuery.refetch()}
                />
              ) : !user ? (
                <div className="space-y-3">
                  {acceptError && (
                    <ErrorAlert compact message={acceptError.message} error={acceptError.error} />
                  )}
                  <p className="text-xs leading-relaxed text-ink-secondary">
                    {preview.requires_email
                      ? `请使用已验证的邮箱（${preview.masked_email}）通过单点登录、GitHub 或邮箱验证码登录后完成加入。`
                      : '请先使用任意已启用的登录方式（如单点登录、GitHub、邮箱验证码或手机号验证码）登录，随后将自动返回此页面完成加入。'}
                  </p>
                  <Button
                    variant="highlight"
                    className="w-full"
                    onClick={() => void navigate(routes.login(routes.invitationAccept(token)))}
                  >
                    <LogIn className="size-4" />
                    前往登录并接受邀请
                  </Button>
                </div>
              ) : (
                <div className="space-y-3">
                  <div className="flex items-center justify-between gap-2 rounded-xl border border-border-soft bg-card px-3 py-2 text-xs">
                    <span className="flex min-w-0 items-center gap-1.5 text-ink-secondary">
                      <UserCheck className="size-3.5 shrink-0 text-ink" />
                      <span
                        className="truncate"
                        title={
                          user.name && user.email
                            ? `${accountDisplay} (${user.email})`
                            : accountDisplay
                        }
                      >
                        当前账号：
                        <strong className="font-semibold text-ink">{accountDisplay}</strong>
                        {user.name && user.email && (
                          <span className="ml-1 font-mono text-muted-foreground">
                            ({user.email})
                          </span>
                        )}
                      </span>
                    </span>
                  </div>

                  {preview.requires_email && !user.email && (
                    <div className="flex items-start gap-2 rounded-xl border-[1.25px] border-ink/60 bg-hl-peach/35 px-3 py-2 text-xs text-ink">
                      <ShieldAlert className="mt-0.5 size-3.5 shrink-0" />
                      <span>
                        当前账号未绑定已验证邮箱，可能需要切换为对应邮箱账号才能接受此邀请。
                      </span>
                    </div>
                  )}

                  {acceptError && (
                    <ErrorAlert compact message={acceptError.message} error={acceptError.error} />
                  )}

                  <div className="flex flex-col gap-2">
                    <Button
                      variant="highlight"
                      className="w-full"
                      disabled={acceptInvitation.isPending || logout.isPending}
                      onClick={() => void handleAccept()}
                    >
                      {acceptInvitation.isPending ? (
                        <>
                          <RefreshCw className="size-4 animate-spin" />
                          正在加入…
                        </>
                      ) : (
                        <>
                          确认加入组织
                          <ArrowRight className="size-4" />
                        </>
                      )}
                    </Button>
                    <Button
                      variant="outline"
                      size="sm"
                      className="w-full"
                      disabled={acceptInvitation.isPending || logout.isPending}
                      onClick={() => void handleSwitchAccount()}
                    >
                      {logout.isPending ? '正在退出…' : '切换其他账号'}
                    </Button>
                  </div>
                </div>
              )}
            </CardContent>
          </Card>
        ) : null}
      </div>
    </div>
  );
}
