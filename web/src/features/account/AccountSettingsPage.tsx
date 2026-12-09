import { type FormEvent, useEffect, useState } from 'react';
import {
  CheckCircle2,
  Github,
  KeyRound,
  Laptop,
  LogOut,
  Mail,
  ShieldAlert,
  ShieldCheck,
  Smartphone,
  Terminal,
  Trash2,
  X,
} from 'lucide-react';
import { useNavigate, useSearchParams } from 'react-router';
import { toast } from 'sonner';
import { routes } from '@/app/routes';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { EmptyState } from '@/components/EmptyState';
import { ErrorAlert } from '@/components/ErrorAlert';
import { PageHeader } from '@/components/PageHeader';
import { StampAvatar } from '@/components/StampAvatar';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Input, Label } from '@/components/ui/input';
import { Skeleton } from '@/components/ui/skeleton';
import { type AuthMethodDescriptor, useCapabilities, useLogout, useMe } from '@/features/auth/api';
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { MAX_USER_NAME_BYTES } from '@/lib/constants';
import { formatDateTime, formatRelativeTime } from '@/lib/format';
import { type FormError, formErrorFrom, hasControlChars, utf8ByteLength } from '@/lib/form-helpers';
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

const PROVIDER_META: Record<string, { label: string; icon: typeof ShieldCheck }> = {
  oidc: { label: '单点登录（SSO）', icon: ShieldCheck },
  github: { label: 'GitHub', icon: Github },
  email: { label: '邮箱验证码', icon: Mail },
  phone: { label: '手机短信', icon: Smartphone },
  demo: { label: '演示体验账号', icon: ShieldCheck },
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
        ? `${provider} 此前已绑定到当前账号，已确认连接状态。`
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
      internal: '绑定过程出现异常，请稍后重试。',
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
  const [formError, setFormError] = useState<FormError | null>(null);
  const updateProfile = useUpdateProfile();

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    const trimmed = name.trim();
    if (!trimmed) {
      setFormError({ message: '昵称不能为空' });
      return;
    }
    if (hasControlChars(trimmed)) {
      setFormError({ message: '昵称不能包含控制字符' });
      return;
    }
    if (utf8ByteLength(trimmed) > MAX_USER_NAME_BYTES) {
      setFormError({ message: `昵称长度不能超过 ${MAX_USER_NAME_BYTES} 字节` });
      return;
    }
    setFormError(null);
    try {
      await updateProfile.mutateAsync(trimmed);
      toast.success('个人昵称已更新');
    } catch (err) {
      setFormError(formErrorFrom(err));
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
            aria-invalid={Boolean(formError)}
            value={name}
            onChange={(e) => {
              setName(e.target.value);
              setFormError(null);
            }}
          />
          <Button
            type="submit"
            variant="highlight"
            disabled={updateProfile.isPending || unchanged || !name.trim()}
          >
            {updateProfile.isPending ? '保存中…' : '保存昵称'}
          </Button>
        </div>
      </div>
      {formError && <ErrorAlert compact message={formError.message} error={formError.error} />}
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
  useDocumentTitle('账号设置');
  const navigate = useNavigate();
  const [searchParams, setSearchParams] = useSearchParams();

  const meQuery = useMe();
  const userId = meQuery.data?.user.id;
  const capabilitiesQuery = useCapabilities();
  const identitiesQuery = useAccountIdentities(userId);
  const sessionsQuery = useAccountSessions(userId);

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
  const userDisplayName = user ? user.name || user.email || `用户 #${user.id}` : '';
  const authMethods = capabilitiesQuery.data?.auth_methods ?? [];
  const redirectBindMethods = authMethods.filter(isRedirectLinkMethod);
  const emailBindMethods = authMethods.filter(isEmailBindMethod);
  const phoneBindMethods = authMethods.filter(isPhoneBindMethod);

  const identities = identitiesQuery.data ?? [];
  const boundProviders = new Set(identities.map((item) => item.provider));
  // 第三方跳转登录（如 GitHub、OIDC）在当前账号已绑定时隐藏重复绑定入口，并等待身份列表就绪避免首屏闪烁；邮箱/手机号仍保留多凭据绑定。
  const availableRedirectBindMethods = identitiesQuery.isPending
    ? []
    : redirectBindMethods.filter((method) => !boundProviders.has(method.id));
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
      toast.success('已下线该设备');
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
    <div className="mx-auto max-w-3xl space-y-8">
      <PageHeader title="账号设置" />

      {callbackBanner && (
        <div
          role="status"
          className={cn(
            'flex items-start justify-between gap-3 rounded-xl border-[1.25px] border-ink/80 px-4 py-3 text-sm text-ink',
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
            className="rounded p-0.5 text-ink-secondary hover:bg-ink/10 hover:text-ink cursor-pointer"
            onClick={() => setCallbackBanner(null)}
          >
            <X className="size-4" />
          </button>
        </div>
      )}

      {/* Section 1: 个人资料 */}
      <section className="space-y-3">
        <h2 className="text-base font-semibold text-ink">个人资料</h2>
        <div className="ink-box overflow-hidden bg-card">
          {user ? (
            <>
              <div className="flex flex-wrap items-center gap-4 border-b border-border-soft px-5 py-4">
                <div className="flex min-w-0 items-center gap-3.5">
                  <StampAvatar
                    seed={user.email || `user-${user.id}`}
                    label={userDisplayName}
                    size="md"
                  />
                  <div className="min-w-0 space-y-0.5">
                    <div
                      className="truncate text-base font-semibold text-ink"
                      title={userDisplayName}
                    >
                      {userDisplayName}
                    </div>
                    <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                      <span>主邮箱</span>
                      <span className="font-mono text-ink-secondary">{user.email || '未设置'}</span>
                    </div>
                  </div>
                </div>
              </div>
              <div className="px-5 py-4">
                <ProfileNameForm key={user.name} initialName={user.name} />
              </div>
            </>
          ) : (
            <div className="p-5">
              <Skeleton className="h-24 w-full rounded-xl" />
            </div>
          )}
        </div>
      </section>

      {/* Section 2: 登录方式 */}
      <section className="space-y-3">
        <h2 className="text-base font-semibold text-ink">登录方式</h2>
        <div className="ink-box overflow-hidden bg-card">
          {identitiesQuery.isPending && (
            <div className="divide-y divide-border-soft" aria-label="正在加载已绑定登录方式">
              <div className="p-5">
                <Skeleton className="h-12 w-full rounded-xl" />
              </div>
              <div className="p-5">
                <Skeleton className="h-12 w-full rounded-xl" />
              </div>
            </div>
          )}

          {identitiesQuery.isError && (
            <div className="p-5">
              <ErrorAlert
                compact
                message={`加载已绑定登录方式失败：${getErrorMessage(identitiesQuery.error)}`}
                error={identitiesQuery.error}
                onRetry={() => void identitiesQuery.refetch()}
              />
            </div>
          )}

          {!identitiesQuery.isPending && !identitiesQuery.isError && identities.length === 0 && (
            <div className="p-5">
              <EmptyState
                icon={KeyRound}
                title="暂无已绑定登录方式"
                description="请为账号绑定至少一种登录方式。"
              />
            </div>
          )}

          {!identitiesQuery.isPending && identities.length > 0 && (
            <>
              <div
                className={cn(
                  'divide-y divide-border-soft',
                  identitiesQuery.isError && 'border-t border-border-soft',
                )}
              >
                {identities.map((item) => {
                  const meta = PROVIDER_META[item.provider] ?? {
                    label: item.provider.toUpperCase(),
                    icon: KeyRound,
                  };
                  const Icon = meta.icon;
                  return (
                    <div
                      key={item.id}
                      className="flex flex-col justify-between gap-3 px-5 py-3.5 transition-colors hover:bg-paper-warm/40 sm:flex-row sm:items-center"
                    >
                      <div className="flex min-w-0 items-start gap-3">
                        <div className="flex size-9 shrink-0 items-center justify-center rounded-lg border-[1.25px] border-ink/70 bg-paper-warm text-ink">
                          <Icon className="size-4" />
                        </div>
                        <div className="min-w-0 space-y-0.5">
                          <div className="flex flex-wrap items-center gap-2">
                            <span className="text-sm font-semibold text-ink">{meta.label}</span>
                            {item.email_verified && <Badge variant="success">已验证</Badge>}
                          </div>
                          <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                            <span
                              className="truncate font-mono text-ink-secondary"
                              title={item.label}
                            >
                              {item.label}
                            </span>
                            <span className="text-ink/30">·</span>
                            <span>绑定于 {formatDateTime(item.created_at)}</span>
                          </div>
                        </div>
                      </div>
                      <div className="flex shrink-0 items-center self-end sm:self-center">
                        <Button
                          variant="destructiveOutline"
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
              </div>
              {!canUnlink && (
                <div className="border-t border-border-soft bg-paper-warm/30 px-5 py-2.5 text-xs text-muted-foreground">
                  当前仅剩 1 种登录方式，请先绑定其他方式后再解绑。
                </div>
              )}
            </>
          )}

          <div className="border-t border-border-soft bg-paper-warm/45 px-5 py-3.5">
            {capabilitiesQuery.isError ? (
              <ErrorAlert
                compact
                message={`获取可用登录方式失败：${getErrorMessage(capabilitiesQuery.error)}`}
                error={capabilitiesQuery.error}
                onRetry={() => void capabilitiesQuery.refetch()}
              />
            ) : (
              <div className="flex flex-wrap items-center gap-2">
                <span className="mr-1 text-xs font-medium text-ink-secondary">添加登录方式</span>
                {availableRedirectBindMethods.map((method) => {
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
                  !identitiesQuery.isPending &&
                  availableRedirectBindMethods.length === 0 &&
                  emailBindMethods.length === 0 &&
                  phoneBindMethods.length === 0 && (
                    <span className="text-xs text-muted-foreground">
                      {redirectBindMethods.length > 0
                        ? '当前可用登录方式均已绑定'
                        : '暂无其他可绑定的登录方式'}
                    </span>
                  )}
              </div>
            )}
          </div>
        </div>
      </section>

      {/* Section 3: 登录设备 */}
      <section className="space-y-3">
        <div className="flex items-center justify-between gap-3">
          <h2 className="text-base font-semibold text-ink">登录设备</h2>
          <Button
            variant="destructiveOutline"
            size="sm"
            disabled={otherSessionsCount === 0 || revokeOtherSessions.isPending}
            onClick={() => setConfirmRevokeOthersOpen(true)}
          >
            下线其他所有设备
          </Button>
        </div>

        <div className="ink-box overflow-hidden bg-card">
          {sessionsQuery.isPending && (
            <div className="divide-y divide-border-soft" aria-label="正在加载活跃设备列表">
              <div className="p-5">
                <Skeleton className="h-14 w-full rounded-xl" />
              </div>
              <div className="p-5">
                <Skeleton className="h-14 w-full rounded-xl" />
              </div>
            </div>
          )}

          {sessionsQuery.isError && (
            <div className="p-5">
              <ErrorAlert
                compact
                message={`加载活跃设备失败：${getErrorMessage(sessionsQuery.error)}`}
                error={sessionsQuery.error}
                onRetry={() => void sessionsQuery.refetch()}
              />
            </div>
          )}

          {!sessionsQuery.isPending && !sessionsQuery.isError && sessions.length === 0 && (
            <div className="p-5">
              <EmptyState
                icon={Laptop}
                title="暂无活跃设备记录"
                description="登录控制台后，活跃设备与会话信息将展示在这里。"
              />
            </div>
          )}

          {!sessionsQuery.isPending && sessions.length > 0 && (
            <div
              className={cn(
                'divide-y divide-border-soft',
                sessionsQuery.isError && 'border-t border-border-soft',
              )}
            >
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
                    className="flex flex-col justify-between gap-3 px-5 py-3.5 transition-colors hover:bg-paper-warm/40 sm:flex-row sm:items-center"
                  >
                    <div className="flex min-w-0 items-start gap-3">
                      <div className="flex size-9 shrink-0 items-center justify-center rounded-lg border-[1.25px] border-ink/70 bg-paper-warm text-ink">
                        <Icon className="size-4" />
                      </div>
                      <div className="min-w-0 space-y-0.5">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="text-sm font-semibold text-ink">
                            {formatSessionSummary(sess)}
                          </span>
                          {sess.current && <Badge variant="secondary">当前设备</Badge>}
                        </div>
                        <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5 text-xs text-muted-foreground">
                          <span className="font-mono text-ink-secondary">
                            {sess.last_ip || 'IP 未记录'}
                          </span>
                          <span className="text-ink/30">·</span>
                          <span title={`最近活跃：${formatDateTime(sess.last_seen_at)}`}>
                            活跃于 {formatRelativeTime(sess.last_seen_at)}
                          </span>
                          <span className="text-ink/30">·</span>
                          <span title={`登录于 ${formatDateTime(sess.created_at)}`}>
                            有效期至 {formatDateTime(sess.expires_at)}
                          </span>
                        </div>
                      </div>
                    </div>
                    <div className="flex shrink-0 items-center self-end sm:self-center">
                      {sess.current ? (
                        <Button
                          variant="ghost"
                          size="sm"
                          disabled={logout.isPending}
                          onClick={() => void handleLogout()}
                        >
                          <LogOut className="size-3.5" />
                          {logout.isPending ? '退出中…' : '退出登录'}
                        </Button>
                      ) : (
                        <Button
                          variant="destructiveOutline"
                          size="sm"
                          aria-label={`踢出会话 #${sess.id}`}
                          disabled={revokeSession.isPending}
                          onClick={() => setRevokingSession(sess)}
                        >
                          下线
                        </Button>
                      )}
                    </div>
                  </div>
                );
              })}
            </div>
          )}
        </div>
      </section>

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
            ? `解绑「${unlinkingIdentity.label}」后，将无法再通过该方式登录当前账号。`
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
        title="确认下线该设备？"
        description={
          revokingSession
            ? `下线「${formatSessionSummary(revokingSession)}」后，该设备需要重新登录才能访问。`
            : ''
        }
        confirmLabel="确认下线"
        pending={revokeSession.isPending}
        onConfirm={handleConfirmRevokeSession}
      />

      <ConfirmDialog
        open={confirmRevokeOthersOpen}
        onOpenChange={(open) => {
          if (!open && !revokeOtherSessions.isPending) setConfirmRevokeOthersOpen(false);
        }}
        title="确认下线其他所有设备？"
        description={`共将下线除当前设备外的 ${otherSessionsCount} 台活跃设备。`}
        confirmLabel="全部下线"
        pending={revokeOtherSessions.isPending}
        onConfirm={handleConfirmRevokeOthers}
      />
    </div>
  );
}
