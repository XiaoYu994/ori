import { type FormEvent, useEffect, useState } from 'react';
import {
  ArrowLeft,
  CheckCircle2,
  Github,
  KeyRound,
  Laptop,
  LogOut,
  Mail,
  MonitorSmartphone,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
  Smartphone,
  Terminal,
  Trash2,
  UserCheck,
  X,
} from 'lucide-react';
import { Link, useNavigate, useSearchParams } from 'react-router';
import { toast } from 'sonner';
import { routes } from '@/app/routes';
import { BrandLogo } from '@/components/BrandLogo';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { EmptyState } from '@/components/EmptyState';
import { ErrorAlert } from '@/components/ErrorAlert';
import { PageHeader } from '@/components/PageHeader';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Input, Label } from '@/components/ui/input';
import { Skeleton } from '@/components/ui/skeleton';
import { type AuthMethodDescriptor, useCapabilities, useLogout, useMe } from '@/features/auth/api';
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { MAX_USER_NAME_BYTES } from '@/lib/constants';
import { formatDateTime, formatRelativeTime } from '@/lib/format';
import { getLastOrgId } from '@/lib/last-org';
import { useDocumentTitle } from '@/lib/use-document-title';
import {
  type AccountIdentity,
  type AccountSession,
  externalNavigation,
  useAccountIdentities,
  useAccountSessions,
  useRevokeOtherSessions,
  useRevokeSession,
  useStartOAuthLink,
  useUnlinkIdentity,
  useUpdateProfile,
} from './api';
import { BindEmailOTPDialog } from './BindEmailOTPDialog';
import { BindPhoneOTPDialog } from './BindPhoneOTPDialog';

const utf8Encoder = new TextEncoder();

const PROVIDER_META: Record<string, { label: string; icon: typeof ShieldCheck }> = {
  oidc: { label: '单点登录（SSO）', icon: ShieldCheck },
  github: { label: 'GitHub', icon: Github },
  email: { label: '邮箱验证码', icon: Mail },
  phone: { label: '手机短信', icon: Smartphone },
};

const DEVICE_LABELS: Record<string, string> = {
  desktop: '桌面端',
  mobile: '移动端',
  tablet: '平板设备',
  bot: '自动化客户端',
  other: '其他设备',
};

const OS_LABELS: Record<string, string> = {
  ios: 'iOS',
  android: 'Android',
  windows: 'Windows',
  macos: 'macOS',
  linux: 'Linux',
  chromeos: 'ChromeOS',
  other: '未知系统',
};

const BROWSER_LABELS: Record<string, string> = {
  chrome: 'Chrome',
  safari: 'Safari',
  firefox: 'Firefox',
  edge: 'Edge',
  opera: 'Opera',
  wechat: '微信内置浏览器',
  wecom: '企业微信',
  dingtalk: '钉钉',
  lark: '飞书 / Lark',
  cli: '命令行工具 (CLI)',
  other: '未知客户端',
};

function formatSessionSummary(sess: AccountSession): string {
  const device = DEVICE_LABELS[sess.device] ?? sess.device;
  const os = OS_LABELS[sess.os] ?? sess.os;
  const browser = BROWSER_LABELS[sess.browser] ?? sess.browser;
  if (sess.browser === 'cli') {
    return browser;
  }
  return `${device} · ${os} · ${browser}`;
}

interface BindCallbackBanner {
  status: 'success' | 'error';
  message: string;
}

function formatProviderName(providerId: string | null): string {
  if (!providerId) return '外部登录方式';
  return PROVIDER_META[providerId]?.label ?? providerId.toUpperCase();
}

function parseBindCallbackBanner(searchParams: URLSearchParams): BindCallbackBanner | null {
  const status = searchParams.get('bind_status');
  const provider = formatProviderName(searchParams.get('provider'));
  if (status === 'success') {
    const alreadyBound = searchParams.get('already_bound') === '1';
    return {
      status: 'success',
      message: alreadyBound
        ? `${provider} 此前已绑定到当前账号，已为你确认连接状态。`
        : `已成功将 ${provider} 绑定到当前账号。`,
    };
  }
  if (status === 'error') {
    const code = searchParams.get('bind_error') ?? 'internal';
    const messageMap: Record<string, string> = {
      conflict: `该 ${provider} 账号已绑定到平台内的其他账号，不能重复绑定或自动合并。`,
      session_mismatch:
        '绑定回调时的登录状态已失效或账号发生了切换，出于安全考虑已中止绑定，请重新发起。',
      cancelled: `已取消 ${provider} 授权绑定。`,
      timeout: `与 ${provider} 通信超时，请稍后再试。`,
      provider_unavailable: `${provider} 服务暂时不可用，请稍后重试。`,
      auth_failed: `${provider} 身份验证未通过，请重试。`,
      internal: '绑定过程出现系统异常，请稍后重试。',
    };
    return {
      status: 'error',
      message: messageMap[code] ?? '绑定失败，请稍后重试。',
    };
  }
  return null;
}

function ProfileNameForm({ initialName }: { initialName: string }) {
  const [name, setName] = useState(initialName);
  const [formError, setFormError] = useState<string | null>(null);
  const updateProfile = useUpdateProfile();

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    const trimmed = name.trim();
    if (!trimmed) {
      setFormError('昵称不能为空');
      return;
    }
    if (utf8Encoder.encode(trimmed).length > MAX_USER_NAME_BYTES) {
      setFormError(`昵称长度不能超过 ${MAX_USER_NAME_BYTES} 字节`);
      return;
    }
    setFormError(null);
    try {
      await updateProfile.mutateAsync(trimmed);
      toast.success('个人昵称已更新');
    } catch (err) {
      setFormError(getErrorMessage(err));
    }
  }

  const unchanged = name.trim() === initialName.trim();

  return (
    <form className="space-y-3" onSubmit={handleSubmit} noValidate>
      <div className="space-y-1.5">
        <Label htmlFor="account-display-name">展示昵称</Label>
        <div className="flex flex-col gap-2 sm:flex-row">
          <Input
            id="account-display-name"
            name="displayName"
            placeholder="输入你的展示昵称"
            className="sm:max-w-sm"
            value={name}
            onChange={(e) => setName(e.target.value)}
          />
          <Button
            type="submit"
            variant="highlight"
            disabled={updateProfile.isPending || unchanged || !name.trim()}
          >
            {updateProfile.isPending ? '保存中…' : '保存昵称'}
          </Button>
        </div>
        <p className="text-xs text-muted-foreground">
          组织成员列表与操作审计将优先显示此昵称，最长 {MAX_USER_NAME_BYTES} 字节。
        </p>
      </div>
      {formError && <ErrorAlert compact message={formError} />}
    </form>
  );
}

function isRedirectLinkMethod(
  m: AuthMethodDescriptor,
): m is AuthMethodDescriptor & { link_url: string } {
  return m.kind === 'redirect' && Boolean(m.link_url);
}

function isEmailBindMethod(
  m: AuthMethodDescriptor,
): m is AuthMethodDescriptor & { send_code_url: string; bind_url: string } {
  return m.kind === 'email_otp' && Boolean(m.send_code_url) && Boolean(m.bind_url);
}

function isPhoneBindMethod(
  m: AuthMethodDescriptor,
): m is AuthMethodDescriptor & { send_code_url: string; bind_url: string } {
  return m.kind === 'phone_otp' && Boolean(m.send_code_url) && Boolean(m.bind_url);
}

export function AccountSettingsPage() {
  useDocumentTitle('账号与设备安全');
  const navigate = useNavigate();
  const [searchParams, setSearchParams] = useSearchParams();

  const meQuery = useMe();
  const capabilitiesQuery = useCapabilities();
  const identitiesQuery = useAccountIdentities();
  const sessionsQuery = useAccountSessions();

  const logout = useLogout();
  const startOAuthLink = useStartOAuthLink();
  const unlinkIdentity = useUnlinkIdentity();
  const revokeSession = useRevokeSession();
  const revokeOtherSessions = useRevokeOtherSessions();

  const [callbackBanner, setCallbackBanner] = useState<BindCallbackBanner | null>(() =>
    parseBindCallbackBanner(searchParams),
  );
  const [emailDialogMethod, setEmailDialogMethod] = useState<{
    id: string;
    sendCodeUrl: string;
    bindUrl: string;
  } | null>(null);
  const [phoneDialogMethod, setPhoneDialogMethod] = useState<{
    id: string;
    sendCodeUrl: string;
    bindUrl: string;
  } | null>(null);
  const [unlinkingIdentity, setUnlinkingIdentity] = useState<AccountIdentity | null>(null);
  const [revokingSession, setRevokingSession] = useState<AccountSession | null>(null);
  const [confirmRevokeOthersOpen, setConfirmRevokeOthersOpen] = useState(false);

  const hasBindCallbackParams =
    searchParams.has('bind_status') ||
    searchParams.has('bind_error') ||
    searchParams.has('provider') ||
    searchParams.has('already_bound');

  useEffect(() => {
    if (!hasBindCallbackParams) return;
    const next = new URLSearchParams(searchParams);
    next.delete('bind_status');
    next.delete('bind_error');
    next.delete('provider');
    next.delete('already_bound');
    setSearchParams(next, { replace: true });
  }, [hasBindCallbackParams, searchParams, setSearchParams]);

  const user = meQuery.data?.user;
  const organizations = meQuery.data?.organizations ?? [];
  const lastOrgId = getLastOrgId();
  const preferredOrg = organizations.find((o) => o.id === lastOrgId) ?? organizations[0];
  const backTarget = preferredOrg ? routes.orgLinks(preferredOrg.id) : routes.onboarding();
  const backLabel = preferredOrg ? '返回工作台' : '返回引导页';

  const authMethods = capabilitiesQuery.data?.auth_methods ?? [];
  const redirectBindMethods = authMethods.filter(isRedirectLinkMethod);
  const emailBindMethods = authMethods.filter(isEmailBindMethod);
  const phoneBindMethods = authMethods.filter(isPhoneBindMethod);

  const identities = identitiesQuery.data ?? [];
  const canUnlink = identities.length > 1;
  const sessions = sessionsQuery.data ?? [];
  const otherSessionsCount = sessions.filter((s) => !s.current).length;

  async function handleStartOAuthLink(linkUrl: string) {
    try {
      const res = await startOAuthLink.mutateAsync(linkUrl);
      externalNavigation.assign(res.authorize_url);
    } catch (err) {
      toast.error(getErrorMessage(err));
    }
  }

  async function handleConfirmUnlink() {
    if (!unlinkingIdentity) return;
    try {
      await unlinkIdentity.mutateAsync(unlinkingIdentity.id);
      toast.success(`已解绑「${unlinkingIdentity.label}」`);
      setUnlinkingIdentity(null);
    } catch (err) {
      toast.error(getErrorMessage(err));
    }
  }

  async function handleConfirmRevokeSession() {
    if (!revokingSession) return;
    try {
      await revokeSession.mutateAsync(revokingSession.id);
      toast.success('已踢出该设备会话，其下次请求将立即失效');
      setRevokingSession(null);
    } catch (err) {
      toast.error(getErrorMessage(err));
    }
  }

  async function handleConfirmRevokeOthers() {
    try {
      const res = await revokeOtherSessions.mutateAsync();
      toast.success(
        res.revoked_count > 0
          ? `已下线其他 ${res.revoked_count} 台活跃设备`
          : '当前没有需要下线的其他活跃设备',
      );
      setConfirmRevokeOthersOpen(false);
    } catch (err) {
      toast.error(getErrorMessage(err));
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
          <div className="flex items-center gap-3">
            <BrandLogo />
          </div>
          <div className="flex items-center gap-2">
            <Link
              to={backTarget}
              className="inline-flex h-8 items-center justify-center gap-1.5 rounded-lg border-[1.25px] border-ink/85 bg-card px-3 text-xs font-medium text-ink transition-colors hover:border-ink hover:bg-paper-warm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink"
            >
              <ArrowLeft className="size-3.5" />
              {backLabel}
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

      <main className="mx-auto max-w-4xl space-y-6 px-4 py-7 sm:px-8">
        <PageHeader
          title="账号与设备安全"
          description="管理你的个人展示昵称、多种登录凭据的绑定与防锁死解绑，以及多设备活跃会话治理。"
        />

        {callbackBanner && (
          <div
            role="status"
            className={cn(
              'flex items-start justify-between gap-3 rounded-xl border-[1.5px] border-ink px-4 py-3 text-sm text-ink ink-shadow-sm',
              callbackBanner.status === 'success' ? 'bg-hl-mint/35' : 'bg-hl-peach/45',
            )}
          >
            <div className="flex items-start gap-2.5">
              {callbackBanner.status === 'success' ? (
                <CheckCircle2 className="mt-0.5 size-4 shrink-0 text-emerald-700" />
              ) : (
                <ShieldAlert className="mt-0.5 size-4 shrink-0 text-stamp-red" />
              )}
              <span>{callbackBanner.message}</span>
            </div>
            <button
              type="button"
              aria-label="关闭绑定结果提示"
              className="rounded p-0.5 text-ink-secondary hover:bg-ink/10 hover:text-ink"
              onClick={() => setCallbackBanner(null)}
            >
              <X className="size-4" />
            </button>
          </div>
        )}

        {/* 基本资料卡片 */}
        <Card className="border-[1.5px] border-ink ink-shadow-sm">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <UserCheck className="size-4" />
              基本资料
            </CardTitle>
            <CardDescription>
              查看账号唯一标识、主档邮箱，或修改在团队中展示的昵称。
            </CardDescription>
          </CardHeader>
          <CardContent className="space-y-4">
            {user ? (
              <>
                <div className="grid gap-3 rounded-xl border-[1.25px] border-border-soft bg-paper-warm/45 p-3.5 text-xs sm:grid-cols-2">
                  <div>
                    <div className="text-muted-foreground">用户 ID</div>
                    <div className="mt-0.5 font-mono font-semibold text-ink">#{user.id}</div>
                  </div>
                  <div>
                    <div className="text-muted-foreground">主档邮箱</div>
                    <div className="mt-0.5 font-medium text-ink">
                      {user.email || '未设置（绑定已验证邮箱后将自动回填）'}
                    </div>
                  </div>
                </div>
                <ProfileNameForm key={user.name} initialName={user.name} />
              </>
            ) : (
              <Skeleton className="h-24 w-full rounded-xl" />
            )}
          </CardContent>
        </Card>

        {/* 已绑定登录方式卡片 */}
        <Card className="border-[1.5px] border-ink ink-shadow-sm">
          <CardHeader className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
            <div>
              <CardTitle className="flex items-center gap-2 text-base">
                <KeyRound className="size-4" />
                已绑定登录方式
              </CardTitle>
              <CardDescription>
                可为当前账号追加多种备用登录方式；系统强制至少保留 1 种方式以防自我锁死。
              </CardDescription>
            </div>
            <Button
              variant="outline"
              size="sm"
              disabled={identitiesQuery.isFetching}
              onClick={() => void identitiesQuery.refetch()}
            >
              <RefreshCw className={cn('size-3.5', identitiesQuery.isFetching && 'animate-spin')} />
              刷新
            </Button>
          </CardHeader>
          <CardContent className="space-y-4">
            {identitiesQuery.isPending && (
              <div className="space-y-2.5" aria-label="正在加载已绑定登录方式">
                <Skeleton className="h-16 w-full rounded-xl" />
                <Skeleton className="h-16 w-full rounded-xl" />
              </div>
            )}

            {identitiesQuery.isError && (
              <ErrorAlert
                compact
                message={`加载已绑定登录方式失败：${getErrorMessage(identitiesQuery.error)}`}
                error={identitiesQuery.error}
                onRetry={() => void identitiesQuery.refetch()}
              />
            )}

            {!identitiesQuery.isPending && !identitiesQuery.isError && identities.length === 0 && (
              <EmptyState
                icon={KeyRound}
                title="暂无已绑定凭据"
                description="请尽快为账号绑定至少一种登录方式。"
              />
            )}

            {!identitiesQuery.isPending && !identitiesQuery.isError && identities.length > 0 && (
              <div className="space-y-2.5">
                {identities.map((item) => {
                  const meta = PROVIDER_META[item.provider] ?? {
                    label: item.provider.toUpperCase(),
                    icon: KeyRound,
                  };
                  const Icon = meta.icon;
                  return (
                    <div
                      key={item.id}
                      className="flex flex-col justify-between gap-3 rounded-xl border-[1.25px] border-ink/80 bg-card px-4 py-3 sm:flex-row sm:items-center"
                    >
                      <div className="flex min-w-0 items-start gap-3">
                        <div className="flex size-9 shrink-0 items-center justify-center rounded-lg border border-ink/40 bg-paper-warm">
                          <Icon className="size-4 text-ink" />
                        </div>
                        <div className="min-w-0 space-y-0.5">
                          <div className="flex flex-wrap items-center gap-2">
                            <span className="text-sm font-semibold text-ink">{meta.label}</span>
                            {item.email_verified && <Badge variant="success">邮箱已验证</Badge>}
                          </div>
                          <div className="truncate font-mono text-xs text-ink-secondary">
                            {item.label}
                          </div>
                          <div className="text-[11px] text-muted-foreground">
                            绑定时间：{formatDateTime(item.created_at)}
                          </div>
                        </div>
                      </div>
                      <div className="flex shrink-0 items-center gap-2 self-end sm:self-center">
                        <Button
                          variant="outline"
                          size="sm"
                          disabled={!canUnlink || unlinkIdentity.isPending}
                          aria-label={`解绑 ${meta.label} ${item.label}`}
                          onClick={() => setUnlinkingIdentity(item)}
                        >
                          <Trash2 className="size-3.5" />
                          解绑
                        </Button>
                      </div>
                    </div>
                  );
                })}
                {!canUnlink && (
                  <p className="text-xs text-muted-foreground">
                    当前仅剩 1 种登录方式，为避免无法登录，请先绑定其他方式后再解绑此项。
                  </p>
                )}
              </div>
            )}

            <div className="border-t border-dashed border-ink/25 pt-4 space-y-2.5">
              <div className="text-xs font-semibold text-ink">绑定新的登录方式</div>
              {capabilitiesQuery.isError ? (
                <ErrorAlert
                  compact
                  message={`获取可用登录方式失败：${getErrorMessage(capabilitiesQuery.error)}`}
                  error={capabilitiesQuery.error}
                  onRetry={() => void capabilitiesQuery.refetch()}
                />
              ) : (
                <div className="flex flex-wrap gap-2">
                  {redirectBindMethods.map((method) => {
                    const meta = PROVIDER_META[method.id] ?? {
                      label: method.id.toUpperCase(),
                      icon: KeyRound,
                    };
                    const Icon = meta.icon;
                    return (
                      <Button
                        key={method.id}
                        variant="outline"
                        size="sm"
                        disabled={startOAuthLink.isPending}
                        onClick={() => void handleStartOAuthLink(method.link_url)}
                      >
                        <Icon className="size-3.5" />
                        绑定 {meta.label}
                      </Button>
                    );
                  })}
                  {emailBindMethods.map((method) => (
                    <Button
                      key={method.id}
                      variant="outline"
                      size="sm"
                      onClick={() =>
                        setEmailDialogMethod({
                          id: method.id,
                          sendCodeUrl: method.send_code_url,
                          bindUrl: method.bind_url,
                        })
                      }
                    >
                      <Mail className="size-3.5" />
                      绑定邮箱验证码
                    </Button>
                  ))}
                  {phoneBindMethods.map((method) => (
                    <Button
                      key={method.id}
                      variant="outline"
                      size="sm"
                      onClick={() =>
                        setPhoneDialogMethod({
                          id: method.id,
                          sendCodeUrl: method.send_code_url,
                          bindUrl: method.bind_url,
                        })
                      }
                    >
                      <Smartphone className="size-3.5" />
                      绑定手机验证码
                    </Button>
                  ))}
                  {capabilitiesQuery.isSuccess &&
                    redirectBindMethods.length === 0 &&
                    emailBindMethods.length === 0 &&
                    phoneBindMethods.length === 0 && (
                      <span className="text-xs text-muted-foreground">
                        服务端当前未开放其他可绑定的登录方式。
                      </span>
                    )}
                </div>
              )}
            </div>
          </CardContent>
        </Card>

        {/* 活跃登录设备卡片 */}
        <Card className="border-[1.5px] border-ink ink-shadow-sm">
          <CardHeader className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
            <div>
              <CardTitle className="flex items-center gap-2 text-base">
                <MonitorSmartphone className="size-4" />
                活跃登录设备
              </CardTitle>
              <CardDescription>
                踢出任意其他设备后，该设备持有的会话将在下次请求时立即返回未登录。活跃时间每 5
                分钟节流更新。
              </CardDescription>
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <Button
                variant="outline"
                size="sm"
                disabled={sessionsQuery.isFetching}
                onClick={() => void sessionsQuery.refetch()}
              >
                <RefreshCw className={cn('size-3.5', sessionsQuery.isFetching && 'animate-spin')} />
                刷新
              </Button>
              <Button
                variant="destructive"
                size="sm"
                disabled={otherSessionsCount === 0 || revokeOtherSessions.isPending}
                onClick={() => setConfirmRevokeOthersOpen(true)}
              >
                下线其他所有设备
              </Button>
            </div>
          </CardHeader>
          <CardContent className="space-y-3">
            {sessionsQuery.isPending && (
              <div className="space-y-2.5" aria-label="正在加载活跃设备列表">
                <Skeleton className="h-20 w-full rounded-xl" />
                <Skeleton className="h-20 w-full rounded-xl" />
              </div>
            )}

            {sessionsQuery.isError && (
              <ErrorAlert
                compact
                message={`加载活跃设备失败：${getErrorMessage(sessionsQuery.error)}`}
                error={sessionsQuery.error}
                onRetry={() => void sessionsQuery.refetch()}
              />
            )}

            {!sessionsQuery.isPending && !sessionsQuery.isError && sessions.length === 0 && (
              <EmptyState icon={Laptop} title="暂无活跃设备记录" description="请刷新页面重试。" />
            )}

            {!sessionsQuery.isPending && !sessionsQuery.isError && sessions.length > 0 && (
              <div className="space-y-2.5">
                {sessions.map((sess) => {
                  const Icon =
                    sess.browser === 'cli'
                      ? Terminal
                      : sess.device === 'mobile'
                        ? Smartphone
                        : Laptop;
                  return (
                    <div
                      key={sess.id}
                      className={cn(
                        'flex flex-col justify-between gap-3 rounded-xl border-[1.25px] px-4 py-3 sm:flex-row sm:items-center',
                        sess.current ? 'border-ink bg-hl-yellow/15' : 'border-ink/75 bg-card',
                      )}
                    >
                      <div className="flex min-w-0 items-start gap-3">
                        <div className="flex size-9 shrink-0 items-center justify-center rounded-lg border border-ink/40 bg-paper-warm">
                          <Icon className="size-4 text-ink" />
                        </div>
                        <div className="min-w-0 space-y-1">
                          <div className="flex flex-wrap items-center gap-2">
                            <span className="text-sm font-semibold text-ink">
                              {formatSessionSummary(sess)}
                            </span>
                            {sess.current && <Badge variant="yellow">当前设备</Badge>}
                          </div>
                          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-ink-secondary">
                            <span>
                              最近 IP：
                              <code className="font-mono text-[11px]">
                                {sess.last_ip || '未记录'}
                              </code>
                            </span>
                            <span>
                              最近活跃：{formatRelativeTime(sess.last_seen_at)}（
                              {formatDateTime(sess.last_seen_at)}）
                            </span>
                          </div>
                          <div className="text-[11px] text-muted-foreground">
                            会话 #{sess.id} · 登录于 {formatDateTime(sess.created_at)} · 有效期至{' '}
                            {formatDateTime(sess.expires_at)}
                          </div>
                        </div>
                      </div>
                      <div className="flex shrink-0 items-center self-end sm:self-center">
                        {sess.current ? (
                          <span className="text-xs text-muted-foreground">
                            如需退出请使用右上角“退出登录”
                          </span>
                        ) : (
                          <Button
                            variant="outline"
                            size="sm"
                            aria-label={`踢出会话 #${sess.id}`}
                            disabled={revokeSession.isPending}
                            onClick={() => setRevokingSession(sess)}
                          >
                            踢出下线
                          </Button>
                        )}
                      </div>
                    </div>
                  );
                })}
              </div>
            )}
          </CardContent>
        </Card>
      </main>

      {emailDialogMethod && (
        <BindEmailOTPDialog
          key={emailDialogMethod.id}
          open
          onOpenChange={(open) => {
            if (!open) setEmailDialogMethod(null);
          }}
          sendCodeUrl={emailDialogMethod.sendCodeUrl}
          bindUrl={emailDialogMethod.bindUrl}
        />
      )}

      {phoneDialogMethod && (
        <BindPhoneOTPDialog
          key={phoneDialogMethod.id}
          open
          onOpenChange={(open) => {
            if (!open) setPhoneDialogMethod(null);
          }}
          sendCodeUrl={phoneDialogMethod.sendCodeUrl}
          bindUrl={phoneDialogMethod.bindUrl}
        />
      )}

      <ConfirmDialog
        open={Boolean(unlinkingIdentity)}
        onOpenChange={(open) => {
          if (!open && !unlinkIdentity.isPending) setUnlinkingIdentity(null);
        }}
        title="确认解绑该登录方式？"
        description={
          unlinkingIdentity
            ? `解绑「${unlinkingIdentity.label}」后，将无法再通过该凭据登录当前账号（不影响你在组织内的成员身份）。`
            : ''
        }
        confirmLabel="确认解绑"
        pending={unlinkIdentity.isPending}
        onConfirm={handleConfirmUnlink}
      />

      <ConfirmDialog
        open={Boolean(revokingSession)}
        onOpenChange={(open) => {
          if (!open && !revokeSession.isPending) setRevokingSession(null);
        }}
        title="确认踢出该设备会话？"
        description={
          revokingSession
            ? `会话 #${revokingSession.id}（${formatSessionSummary(revokingSession)}）将立即失效，该设备需要重新登录才能访问。`
            : ''
        }
        confirmLabel="踢出下线"
        pending={revokeSession.isPending}
        onConfirm={handleConfirmRevokeSession}
      />

      <ConfirmDialog
        open={confirmRevokeOthersOpen}
        onOpenChange={(open) => {
          if (!open && !revokeOtherSessions.isPending) setConfirmRevokeOthersOpen(false);
        }}
        title="确认下线其他所有设备？"
        description={`共将吊销当前设备以外的 ${otherSessionsCount} 台活跃会话，本设备登录状态保持不变。`}
        confirmLabel="全部下线"
        pending={revokeOtherSessions.isPending}
        onConfirm={handleConfirmRevokeOthers}
      />
    </div>
  );
}
