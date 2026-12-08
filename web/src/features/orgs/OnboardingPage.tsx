import { type FormEvent, useEffect, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { ArrowRight, LogOut, Settings } from 'lucide-react';
import { Link, Navigate, useNavigate } from 'react-router';
import { toast } from 'sonner';
import { routes } from '@/app/routes';
import { BrandLogo } from '@/components/BrandLogo';
import { CourierCat } from '@/components/CourierCat';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Input, Label } from '@/components/ui/input';
import { Skeleton } from '@/components/ui/skeleton';
import {
  authKeys,
  isMeUnauthenticatedError,
  useAllowOrgCreate,
  useLogout,
  useMe,
} from '@/features/auth/api';
import { getErrorMessage, setUnauthorizedHandler } from '@/lib/api-client';
import { subscribeAuthLogout, subscribeAuthSessionChanged } from '@/lib/auth-broadcast';
import { MAX_ORG_NAME_BYTES } from '@/lib/constants';
import { type FormError, formErrorFrom, hasControlChars, utf8ByteLength } from '@/lib/form-helpers';
import { useDocumentTitle } from '@/lib/use-document-title';
import { useDraftIdempotencyKey } from '@/lib/use-idempotency-key';
import { useCreateOrg } from './api';

export function OnboardingPage() {
  useDocumentTitle('初始化组织');
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const meQuery = useMe();
  const allowOrgCreate = useAllowOrgCreate();
  const createOrg = useCreateOrg();
  const logout = useLogout();
  const idem = useDraftIdempotencyKey();
  const handling401Ref = useRef(false);
  const [name, setName] = useState('');
  const [formError, setFormError] = useState<FormError | null>(null);

  useEffect(() => {
    setUnauthorizedHandler(() => {
      if (handling401Ref.current) return;
      handling401Ref.current = true;
      queryClient.clear();
      toast.error('登录状态已过期，请重新登录');
      void navigate(routes.login(routes.onboarding()), { replace: true });
    });
    return () => {
      setUnauthorizedHandler(null);
    };
  }, [navigate, queryClient]);

  useEffect(() => {
    return subscribeAuthLogout(() => {
      if (handling401Ref.current) return;
      handling401Ref.current = true;
      queryClient.clear();
      toast.info('账号已在其他标签页退出登录');
      void navigate(routes.login(routes.onboarding()), { replace: true });
    });
  }, [navigate, queryClient]);

  useEffect(() => {
    return subscribeAuthSessionChanged(() => {
      void queryClient.invalidateQueries({ queryKey: authKeys.me });
    });
  }, [queryClient]);

  if (meQuery.isPending) {
    return (
      <div className="flex min-h-screen items-center justify-center bg-paper-dots p-6">
        <Skeleton className="h-72 w-full max-w-md rounded-2xl" />
      </div>
    );
  }

  if (meQuery.isError && !meQuery.data) {
    if (isMeUnauthenticatedError(meQuery.error)) {
      return <Navigate to={routes.login()} replace />;
    }
    return (
      <div className="flex min-h-screen items-center justify-center bg-paper-dots p-6">
        <ErrorAlert
          className="w-full max-w-md"
          message={`加载会话失败：${getErrorMessage(meQuery.error)}`}
          error={meQuery.error}
          onRetry={() => void meQuery.refetch()}
        />
      </div>
    );
  }

  const firstOrg = meQuery.data.organizations[0];
  if (firstOrg) {
    return <Navigate to={routes.orgLinks(firstOrg.id)} replace />;
  }

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    const trimmed = name.trim();
    if (!trimmed) {
      setFormError({ message: '请输入组织名称' });
      return;
    }
    if (hasControlChars(trimmed)) {
      setFormError({ message: '组织名称不能包含控制字符' });
      return;
    }
    if (utf8ByteLength(trimmed) > MAX_ORG_NAME_BYTES) {
      setFormError({ message: '组织名称过长，请精简后再试' });
      return;
    }
    setFormError(null);
    try {
      const created = await createOrg.mutateAsync({
        name: trimmed,
        idempotencyKey: idem.getKey(trimmed),
      });
      idem.reset();
      toast.success(`欢迎来到 ${created.name}`);
      void navigate(routes.orgLinks(created.id), { replace: true });
    } catch (err) {
      setFormError(formErrorFrom(err));
    }
  }

  async function handleLogout() {
    try {
      await logout.mutateAsync();
      void navigate(routes.login(), { replace: true });
    } catch (err) {
      toast.error(getErrorMessage(err));
    }
  }

  return (
    <div className="flex min-h-screen flex-col items-center justify-center bg-paper-dots px-4 py-12">
      <div className="w-full max-w-md space-y-5">
        <div className="flex items-center justify-between">
          <BrandLogo />
          <div className="flex items-center gap-1.5">
            <Link
              to={routes.accountSettings()}
              className="inline-flex h-8 items-center justify-center gap-1.5 rounded-lg border-[1.25px] border-ink/85 bg-card px-3 text-xs font-medium text-ink transition-colors hover:border-ink hover:bg-paper-warm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink"
            >
              <Settings className="size-3.5" />
              账号设置
            </Link>
            <Button
              variant="ghost"
              size="sm"
              disabled={logout.isPending}
              onClick={() => void handleLogout()}
            >
              <LogOut className="size-3.5" />
              {logout.isPending ? '退出中…' : '退出'}
            </Button>
          </div>
        </div>

        <Card className="border-[1.5px] border-ink ink-shadow">
          <CardHeader className="space-y-2 pb-3">
            <div className="flex items-center justify-between gap-2">
              <div className="space-y-1.5">
                <span className="hl-swipe-yellow inline-block px-2 py-0.5 text-xs font-semibold text-ink">
                  {allowOrgCreate ? '初始化工作台' : '等待组织邀请'}
                </span>
                <CardTitle className="text-xl">
                  {allowOrgCreate ? '创建你的第一个组织' : '当前账号暂未加入组织'}
                </CardTitle>
              </div>
              <CourierCat pose="success" className="size-16 shrink-0" />
            </div>
            <CardDescription>
              {allowOrgCreate
                ? '每个组织拥有完全隔离的短链、统计、成员与 API\u00A0Key 空间。创建后你将自动成为所有者。'
                : '当前工作台仅限受邀加入，暂未开放自助创建组织。请通过管理员发送的邀请链接加入对应组织。'}
            </CardDescription>
          </CardHeader>
          <CardContent className="space-y-4">
            <p className="text-xs text-muted-foreground">
              当前账号：
              <strong className="font-semibold text-ink">
                {meQuery.data.user.name ||
                  meQuery.data.user.email ||
                  `用户 #${meQuery.data.user.id}`}
              </strong>
            </p>
            {allowOrgCreate ? (
              <form className="space-y-4" onSubmit={handleSubmit} noValidate>
                <div className="space-y-2">
                  <Label htmlFor="first-org-name">组织名称</Label>
                  <Input
                    id="first-org-name"
                    placeholder="例如：Acme Studio"
                    autoFocus
                    required
                    aria-invalid={Boolean(formError)}
                    value={name}
                    onChange={(e) => {
                      setName(e.target.value);
                      setFormError(null);
                    }}
                  />
                </div>
                {formError && (
                  <ErrorAlert compact message={formError.message} error={formError.error} />
                )}
                <Button
                  type="submit"
                  variant="highlight"
                  className="w-full"
                  disabled={createOrg.isPending}
                >
                  {createOrg.isPending ? '创建中…' : '创建组织并进入工作台'}
                  <ArrowRight className="size-4" />
                </Button>
              </form>
            ) : (
              <div className="rounded-lg border-[1.25px] border-ink/75 bg-paper-warm px-3.5 py-3 text-xs leading-relaxed text-ink-secondary">
                若已收到邀请链接，请直接打开链接完成加入；如需申请独立组织体验权限，请联系站点管理员。
              </div>
            )}
          </CardContent>
        </Card>
      </div>
    </div>
  );
}
