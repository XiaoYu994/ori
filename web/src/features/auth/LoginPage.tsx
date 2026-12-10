import { useEffect, useState } from 'react';
import {
  BarChart3,
  Github,
  KeyRound,
  Layers,
  MailCheck,
  ShieldAlert,
  ShieldCheck,
  X,
} from 'lucide-react';
import { Navigate, useNavigate, useSearchParams } from 'react-router';
import { ROUTE_PATTERNS } from '@/app/routes';
import { BrandLogo } from '@/components/BrandLogo';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Badge } from '@/components/ui/badge';
import { Card, CardContent } from '@/components/ui/card';
import { SegmentedControl, type SegmentedOption } from '@/components/ui/segmented-control';
import { Skeleton } from '@/components/ui/skeleton';
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { ENDPOINTS } from '@/lib/endpoints';
import { useDocumentTitle } from '@/lib/use-document-title';
import { type AuthMethodDescriptor, useCapabilities, useMe } from './api';
import { DemoLoginSection } from './DemoLoginSection';
import { EmailOTPLoginForm } from './EmailOTPLoginForm';
import { PhoneOTPLoginForm } from './PhoneOTPLoginForm';
import { sanitizeReturnTo } from './return-to';

function isRedirectMethod(
  m: AuthMethodDescriptor,
): m is AuthMethodDescriptor & { login_url: string } {
  return m.kind === 'redirect' && Boolean(m.login_url);
}

function isPhoneOTPMethod(
  m: AuthMethodDescriptor,
): m is AuthMethodDescriptor & { send_code_url: string; verify_code_url: string } {
  return m.kind === 'phone_otp' && Boolean(m.send_code_url) && Boolean(m.verify_code_url);
}

function isEmailOTPMethod(
  m: AuthMethodDescriptor,
): m is AuthMethodDescriptor & { send_code_url: string; verify_code_url: string } {
  return m.kind === 'email_otp' && Boolean(m.send_code_url) && Boolean(m.verify_code_url);
}

function isDemoMethod(m: AuthMethodDescriptor): m is AuthMethodDescriptor & { login_url: string } {
  return m.kind === 'demo' && Boolean(m.login_url);
}

type OTPChannelTab = 'email_otp' | 'phone_otp';
type ShowcaseEntryTab = 'demo' | 'account';
type TabTransition = 'none' | 'forward' | 'back';

const SHOWCASE_ENTRY_OPTIONS: ReadonlyArray<SegmentedOption<ShowcaseEntryTab>> = [
  { value: 'demo', label: '在线演示' },
  { value: 'account', label: '账号登录' },
];

const SHOWCASE_HIGHLIGHTS = [
  {
    icon: ShieldCheck,
    iconBgClass: 'bg-hl-yellow/65',
    title: '多层异步安全风控',
    description: '15 万+ 威胁情报与大模型语义研判，命中高危目标自动封禁并实时推送',
  },
  {
    icon: BarChart3,
    iconBgClass: 'bg-hl-peach/55',
    title: '热点缓存与实时分析',
    description: 'Redis 302 边缘跳转、防击穿缓存与 59 天访问趋势及地域分布看板',
  },
  {
    icon: Layers,
    iconBgClass: 'bg-hl-mint/65',
    title: '多租户与细粒度 RBAC',
    description: 'PostgreSQL 行级安全隔离、多角色协作与不可变组织审计日志',
  },
] as const;

const REDIRECT_METHOD_META: Record<
  string,
  { label: string; compactLabel: string; icon: typeof ShieldCheck; primary?: boolean }
> = {
  oidc: {
    label: '使用单点登录（SSO）',
    compactLabel: '单点登录 SSO',
    icon: ShieldCheck,
    primary: true,
  },
  github: {
    label: '使用 GitHub 账号登录',
    compactLabel: 'GitHub',
    icon: Github,
  },
};

/*
  明信片右上角斜贴齿孔纸飞机邮票：
  复用全站 StampAvatar 的锯齿邮票轮廓与折羽纸飞机母题，
  作为登录页轻盈的品牌视觉锚点。
*/
function PostagePlaneStamp() {
  return (
    <span
      aria-hidden="true"
      className="ori-stamp-land relative inline-flex size-11 shrink-0 select-none items-center justify-center"
    >
      <svg viewBox="0 0 40 40" className="absolute inset-0 size-full" fill="none">
        <path
          d="M4 2H9A2.2 2.2 0 0 0 13 2H18A2.2 2.2 0 0 0 22 2H27A2.2 2.2 0 0 0 31 2H36A2 2 0 0 1 38 4V9A2.2 2.2 0 0 0 38 13V18A2.2 2.2 0 0 0 38 22V27A2.2 2.2 0 0 0 38 31V36A2 2 0 0 1 36 38H31A2.2 2.2 0 0 0 27 38H22A2.2 2.2 0 0 0 18 38H13A2.2 2.2 0 0 0 9 38H4A2 2 0 0 1 2 36V31A2.2 2.2 0 0 0 2 27V22A2.2 2.2 0 0 0 2 18V13A2.2 2.2 0 0 0 2 9V4A2 2 0 0 1 4 2Z"
          fill="#FFFFFF"
          stroke="#1F1E1B"
          strokeWidth="1.4"
        />
      </svg>
      <span className="relative z-10 flex size-7 items-center justify-center rounded-[2px] border border-ink/80 bg-hl-yellow/75">
        <svg viewBox="0 0 28 28" className="size-4" fill="none">
          <path
            d="M23.5 5.5L5.2 13.1L12.1 16L14.8 22.8L23.5 5.5Z"
            fill="#FFFFFF"
            stroke="#1F1E1B"
            strokeWidth="1.7"
            strokeLinejoin="round"
          />
          <path d="M23.5 5.5L12.1 16" stroke="#1F1E1B" strokeWidth="1.5" strokeLinecap="round" />
        </svg>
      </span>
    </span>
  );
}

// 锚定在卡片右上肩起飞的折纸纸飞机，宽屏始终与主卡保持近景联动。
function FlyingOrigamiPlane() {
  return (
    <svg
      aria-hidden="true"
      className="pointer-events-none absolute -right-16 -top-11 hidden w-32 select-none lg:block"
      viewBox="0 0 160 110"
      fill="none"
    >
      <path
        className="ori-dash-flow"
        d="M12 92C42 82 64 46 108 32"
        stroke="#1F1E1B"
        strokeOpacity="0.45"
        strokeWidth="1.6"
        strokeDasharray="4 5"
        strokeLinecap="round"
      />
      <g className="ori-plane-float">
        <path
          d="M144 16L104 30L118 38L124 52L144 16Z"
          fill="#FEF08A"
          stroke="#1F1E1B"
          strokeWidth="1.8"
          strokeLinejoin="round"
        />
        <path d="M144 16L118 38" stroke="#1F1E1B" strokeWidth="1.5" strokeLinecap="round" />
        <path d="M118 38L129 44" stroke="#1F1E1B" strokeWidth="1.2" strokeLinecap="round" />
      </g>
    </svg>
  );
}

/*
  公开演示站左侧产品简介区：
  无重框纯排版，在暖纸点阵背景上呈现 Ori 折羽的核心工程能力；
  移动端自动沉至演示卡片下方，确保首屏直达一键体验入口。
*/
function ShowcaseIntro() {
  return (
    <div className="ori-fade-up order-2 min-w-0 space-y-6 lg:order-1">
      <div className="hidden items-center gap-2.5 lg:flex">
        <BrandLogo size="md" />
        <Badge
          variant="outline"
          className="border-ink/80 bg-hl-yellow/70 px-2.5 py-0.5 text-xs font-semibold text-ink"
        >
          公开演示站
        </Badge>
      </div>

      <div className="hidden space-y-3 lg:block">
        <h2 className="text-3xl font-bold leading-[1.25] tracking-tight text-ink">
          轻量、可观测的
          <br />
          <span className="ori-hl-brush">多租户短链平台</span>
        </h2>
        <p className="max-w-md text-sm leading-relaxed text-ink-secondary">
          基于 Go、PostgreSQL 与 Redis
          构建。右侧一键免密进入演示工作台，完整体验短链管理、点击看板与异步安全风控。
        </p>
      </div>

      <ul className="space-y-4">
        {SHOWCASE_HIGHLIGHTS.map((item) => {
          const Icon = item.icon;
          return (
            <li key={item.title} className="flex items-start gap-3.5">
              <span
                aria-hidden="true"
                className={cn(
                  'mt-0.5 flex size-9 shrink-0 items-center justify-center rounded-lg border-[1.25px] border-ink/85 text-ink ink-shadow-sm',
                  item.iconBgClass,
                )}
              >
                <Icon className="size-4" />
              </span>
              <div className="min-w-0">
                <div className="text-sm font-semibold text-ink">{item.title}</div>
                <p className="mt-0.5 text-xs leading-relaxed text-ink-secondary">
                  {item.description}
                </p>
              </div>
            </li>
          );
        })}
      </ul>
    </div>
  );
}

const PRIMARY_REDIRECT_LINK_CLASS =
  'inline-flex h-10 w-full min-w-0 items-center justify-center gap-2 rounded-lg border-[1.5px] border-ink bg-hl-yellow px-4 text-sm font-semibold text-ink ink-shadow-sm ink-pressable hover:bg-[#fde047] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink focus-visible:ring-offset-2 focus-visible:ring-offset-paper';

const OUTLINE_REDIRECT_LINK_CLASS =
  'inline-flex h-10 w-full min-w-0 items-center justify-center gap-2 rounded-lg border-[1.25px] border-ink/85 bg-card px-3 text-sm font-medium text-ink ink-pressable hover:border-ink hover:bg-paper-warm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink focus-visible:ring-offset-2 focus-visible:ring-offset-paper';

function formatAuthProviderLabel(providerId: string | null): string {
  if (!providerId) return '外部账号';
  if (providerId === 'oidc') return '单点登录（SSO）';
  if (providerId === 'github') return 'GitHub';
  return providerId.toUpperCase();
}

function parseAuthErrorBanner(searchParams: URLSearchParams): string | null {
  const code = searchParams.get('auth_error');
  if (!code) return null;
  const provider = formatAuthProviderLabel(searchParams.get('provider'));
  switch (code) {
    case 'cancelled':
      return `已取消 ${provider} 登录授权。`;
    case 'invalid_state':
      return `登录状态已过期或校验未通过，请重新发起 ${provider} 登录。`;
    case 'timeout':
      return `与 ${provider} 通信超时，请稍后再试。`;
    case 'provider_unavailable':
      return `${provider} 服务暂时不可用，请稍后重试或改用其他登录方式。`;
    case 'auth_failed':
      return `${provider} 身份验证未通过，请重试。`;
    case 'registration_closed':
      return '当前暂未开放公开注册，仅限已有账号或受邀用户登录。';
    default:
      return `${provider} 登录失败，请重试或改用其他方式。`;
  }
}

function extractInviteTokenFromReturnTo(returnTo: string): string | undefined {
  if (!returnTo.startsWith(`${ROUTE_PATTERNS.invitationAccept}?`)) {
    return undefined;
  }
  const query = returnTo.slice(returnTo.indexOf('?') + 1);
  const tok = new URLSearchParams(query).get('token')?.trim();
  return tok || undefined;
}

export function LoginPage() {
  useDocumentTitle('登录');
  const navigate = useNavigate();
  const [searchParams, setSearchParams] = useSearchParams();
  const returnTo = sanitizeReturnTo(searchParams.get('return_to'));
  const [authErrorBanner, setAuthErrorBanner] = useState<string | null>(() =>
    parseAuthErrorBanner(searchParams),
  );
  const [selectedOTPTab, setSelectedOTPTab] = useState<OTPChannelTab | null>(null);
  const [selectedShowcaseTab, setSelectedShowcaseTab] = useState<ShowcaseEntryTab | null>(null);
  const [tabTransition, setTabTransition] = useState<TabTransition>('none');

  const hasAuthErrorParams = searchParams.has('auth_error') || searchParams.has('provider');
  useEffect(() => {
    if (!hasAuthErrorParams) return;
    const next = new URLSearchParams(searchParams);
    next.delete('auth_error');
    next.delete('provider');
    setSearchParams(next, { replace: true });
  }, [hasAuthErrorParams, searchParams, setSearchParams]);

  const meQuery = useMe();
  const capabilitiesQuery = useCapabilities();

  if (meQuery.data) {
    return <Navigate to={returnTo} replace />;
  }

  const capabilities = capabilitiesQuery.data;
  const authMethods = capabilities?.auth_methods ?? [];
  const redirectMethods = authMethods.filter(isRedirectMethod);
  const emailOTPMethods = authMethods.filter(isEmailOTPMethod);
  const phoneOTPMethods = authMethods.filter(isPhoneOTPMethod);
  const demoMethods = authMethods.filter(isDemoMethod);
  const demoEnabled = Boolean(capabilities?.auth?.demo) || demoMethods.length > 0;
  const demoLoginUrl = demoMethods[0]?.login_url;
  const isInviteOnly = capabilities?.auth?.registration_mode === 'invite_only';
  const inviteToken = extractInviteTokenFromReturnTo(returnTo);
  const isInvitationReturn = returnTo.startsWith(ROUTE_PATTERNS.invitationAccept);
  const isShowcaseMode = isInviteOnly && demoEnabled && !isInvitationReturn;
  const hasEmailOTP = emailOTPMethods.length > 0;
  const hasPhoneOTP = phoneOTPMethods.length > 0;
  const hasBothOTP = hasEmailOTP && hasPhoneOTP;
  const activeOTPTab: OTPChannelTab = hasBothOTP
    ? (selectedOTPTab ?? 'email_otp')
    : hasEmailOTP
      ? 'email_otp'
      : 'phone_otp';
  const unsupportedMethods = authMethods.filter(
    (m) => !isRedirectMethod(m) && !isEmailOTPMethod(m) && !isPhoneOTPMethod(m) && !isDemoMethod(m),
  );
  const hasAnyMethod = authMethods.length > 0 || demoEnabled;
  const hasOTPMethod = hasEmailOTP || hasPhoneOTP;
  const hasStandardInteractiveMethod = redirectMethods.length > 0 || hasOTPMethod;
  const hasInteractiveMethod = hasStandardInteractiveMethod || demoEnabled;
  const checkingSession = meQuery.isPending;
  const useCompactRedirectGrid = hasOTPMethod && redirectMethods.length >= 2;
  const showShowcaseTabs = isShowcaseMode && hasStandardInteractiveMethod;
  const activeShowcaseTab: ShowcaseEntryTab =
    selectedShowcaseTab ?? (authErrorBanner ? 'account' : 'demo');
  const showDemoPanel = isShowcaseMode
    ? !showShowcaseTabs || activeShowcaseTab === 'demo'
    : demoEnabled;
  const showStandardPanel =
    !isShowcaseMode || (showShowcaseTabs && activeShowcaseTab === 'account');
  const cardHeading = isShowcaseMode && activeShowcaseTab === 'demo' ? '在线体验' : '登录工作台';

  function handleSelectOTPTab(next: OTPChannelTab) {
    if (next === activeOTPTab) return;
    setTabTransition(next === 'phone_otp' ? 'forward' : 'back');
    setSelectedOTPTab(next);
  }

  const loginCard = (
    <div
      className={cn(
        'relative z-10 w-full max-w-[420px]',
        isShowcaseMode && 'order-1 mx-auto lg:order-2 lg:mx-0',
      )}
    >
      <FlyingOrigamiPlane />

      <div className="relative z-10 space-y-4">
        <div
          className={cn(
            'ori-fade-up flex items-center justify-between px-0.5',
            isShowcaseMode && 'lg:hidden',
          )}
        >
          <BrandLogo size="sm" />
          <span className="text-xs font-medium text-muted-foreground">
            {isShowcaseMode ? '公开演示站' : '短链工作台'}
          </span>
        </div>

        <Card className="ori-card-enter overflow-hidden border-[1.5px] border-ink ink-shadow">
          <div className="hachure-yellow h-1.5 w-full border-b border-ink" aria-hidden="true" />

          <CardContent className="space-y-5 p-6">
            <div className="flex items-center justify-between gap-3">
              <h1 className="text-xl font-bold tracking-tight text-ink">
                <span className="ori-hl-brush">{cardHeading}</span>
              </h1>
              <PostagePlaneStamp />
            </div>

            {showShowcaseTabs && (
              <SegmentedControl<ShowcaseEntryTab>
                value={activeShowcaseTab}
                options={SHOWCASE_ENTRY_OPTIONS}
                onChange={setSelectedShowcaseTab}
                ariaLabel="切换演示体验或账号登录"
                size="md"
                className="grid w-full grid-cols-2"
              />
            )}

            {authErrorBanner && (
              <div
                role="alert"
                className="flex items-start justify-between gap-2.5 rounded-lg border-[1.25px] border-stamp-red bg-red-50/90 px-3 py-2.5 text-xs font-medium text-[#991b1b]"
              >
                <span className="flex min-w-0 items-start gap-2">
                  <ShieldAlert className="mt-0.5 size-3.5 shrink-0 text-stamp-red" />
                  <span>{authErrorBanner}</span>
                </span>
                <button
                  type="button"
                  aria-label="关闭登录错误提示"
                  className="shrink-0 cursor-pointer rounded p-0.5 text-[#991b1b]/80 hover:bg-red-100 hover:text-[#991b1b]"
                  onClick={() => setAuthErrorBanner(null)}
                >
                  <X className="size-3.5" />
                </button>
              </div>
            )}

            {isInvitationReturn && (
              <div className="flex items-start gap-2 rounded-lg border-[1.25px] border-ink bg-hl-mint/40 px-3 py-2.5 text-xs font-medium text-ink">
                <MailCheck className="mt-0.5 size-3.5 shrink-0" />
                <span>登录后将自动返回继续处理你的组织邀请。</span>
              </div>
            )}

            {!isInvitationReturn && isInviteOnly && showStandardPanel && (
              <p className="text-xs leading-relaxed text-muted-foreground">
                当前工作台暂未开放公开注册，仅限已有账号或受邀用户登录。
              </p>
            )}

            {(checkingSession || capabilitiesQuery.isPending) && (
              <div className="space-y-3" aria-label="正在检查登录状态">
                <Skeleton className="h-10 w-full rounded-lg" />
                <Skeleton className="h-10 w-full rounded-lg" />
              </div>
            )}

            {!checkingSession && capabilitiesQuery.isError && (
              <ErrorAlert
                compact
                message={`无法获取登录方式：${getErrorMessage(capabilitiesQuery.error)}`}
                error={capabilitiesQuery.error}
                onRetry={() => void capabilitiesQuery.refetch()}
              />
            )}

            {!checkingSession && capabilities && !hasAnyMethod && (
              <div className="rounded-lg border-[1.25px] border-ink/70 bg-hl-peach/35 px-3.5 py-3 text-sm text-ink">
                暂未开放任何登录方式，请联系工作台管理员检查登录配置。
              </div>
            )}

            {!checkingSession && hasInteractiveMethod && (
              <div className="space-y-4">
                {isShowcaseMode && showDemoPanel && (
                  <DemoLoginSection
                    loginUrl={demoLoginUrl}
                    personas={capabilities?.auth?.demo_personas}
                    allowedHosts={capabilities?.auth?.demo_allowed_hosts}
                    onLoggedIn={() => void navigate(returnTo, { replace: true })}
                  />
                )}

                {showStandardPanel && hasOTPMethod && (
                  <div className="space-y-4">
                    {hasBothOTP && (
                      <div
                        role="group"
                        aria-label="选择验证码登录方式"
                        className="relative isolate grid grid-cols-2 border-b border-border-soft"
                      >
                        <button
                          type="button"
                          aria-pressed={activeOTPTab === 'email_otp'}
                          onClick={() => handleSelectOTPTab('email_otp')}
                          className={cn(
                            'relative z-10 cursor-pointer pb-2.5 text-center text-xs font-semibold transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink',
                            activeOTPTab === 'email_otp'
                              ? 'text-ink'
                              : 'text-muted-foreground hover:text-ink',
                          )}
                        >
                          邮箱验证码
                        </button>
                        <button
                          type="button"
                          aria-pressed={activeOTPTab === 'phone_otp'}
                          onClick={() => handleSelectOTPTab('phone_otp')}
                          className={cn(
                            'relative z-10 cursor-pointer pb-2.5 text-center text-xs font-semibold transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink',
                            activeOTPTab === 'phone_otp'
                              ? 'text-ink'
                              : 'text-muted-foreground hover:text-ink',
                          )}
                        >
                          手机验证码
                        </button>
                        <span
                          aria-hidden="true"
                          className={cn(
                            'pointer-events-none absolute -bottom-[1.5px] left-0 z-0 h-[3px] w-1/2 rounded-full bg-ink transition-transform duration-200 ease-out before:absolute before:inset-x-0 before:-top-1 before:bottom-[2px] before:-z-10 before:rounded-sm before:bg-hl-yellow',
                            activeOTPTab === 'phone_otp' ? 'translate-x-full' : 'translate-x-0',
                          )}
                        />
                      </div>
                    )}

                    <div
                      key={activeOTPTab}
                      className={cn(
                        tabTransition === 'forward' && 'ori-step-forward',
                        tabTransition === 'back' && 'ori-step-back',
                      )}
                    >
                      {hasEmailOTP &&
                        (!hasBothOTP || activeOTPTab === 'email_otp') &&
                        emailOTPMethods.map((method) => (
                          <EmailOTPLoginForm
                            key={method.id}
                            id={method.id}
                            sendCodeUrl={method.send_code_url}
                            verifyCodeUrl={method.verify_code_url}
                            returnTo={returnTo}
                            inviteToken={inviteToken}
                          />
                        ))}

                      {hasPhoneOTP &&
                        (!hasBothOTP || activeOTPTab === 'phone_otp') &&
                        phoneOTPMethods.map((method) => (
                          <PhoneOTPLoginForm
                            key={method.id}
                            id={method.id}
                            sendCodeUrl={method.send_code_url}
                            verifyCodeUrl={method.verify_code_url}
                            returnTo={returnTo}
                            inviteToken={inviteToken}
                          />
                        ))}
                    </div>
                  </div>
                )}

                {showStandardPanel && hasOTPMethod && redirectMethods.length > 0 && (
                  <div className="relative py-0.5">
                    <div className="absolute inset-0 flex items-center" aria-hidden="true">
                      <span className="w-full border-t border-dashed border-ink/30" />
                    </div>
                    <div className="relative flex justify-center text-xs">
                      <span className="bg-card px-2.5 text-muted-foreground">
                        或通过第三方账号继续
                      </span>
                    </div>
                  </div>
                )}

                {showStandardPanel && redirectMethods.length > 0 && (
                  <div
                    className={cn(
                      useCompactRedirectGrid
                        ? 'grid grid-cols-1 gap-2.5 sm:grid-cols-2'
                        : 'space-y-2.5',
                    )}
                  >
                    {redirectMethods.map((method, index) => {
                      const meta = REDIRECT_METHOD_META[method.id] ?? {
                        label: `使用 ${method.id.toUpperCase()} 登录`,
                        compactLabel: method.id.toUpperCase(),
                        icon: KeyRound,
                      };
                      const Icon = meta.icon;
                      // 仅当未开启 OTP 时才把主外部登录升格为荧光黄，保证整张卡片始终只有一个主 CTA 焦点。
                      const isPrimary = !hasOTPMethod && (meta.primary ?? index === 0);
                      return (
                        <a
                          key={method.id}
                          href={ENDPOINTS.auth.redirectLogin(method.login_url, returnTo)}
                          className={cn(
                            isPrimary ? PRIMARY_REDIRECT_LINK_CLASS : OUTLINE_REDIRECT_LINK_CLASS,
                            useCompactRedirectGrid && 'text-xs',
                          )}
                        >
                          <Icon className="size-4 shrink-0" />
                          <span className="truncate" title={meta.label}>
                            {useCompactRedirectGrid ? meta.compactLabel : meta.label}
                          </span>
                        </a>
                      );
                    })}
                  </div>
                )}

                {!isShowcaseMode && demoEnabled && hasStandardInteractiveMethod && (
                  <div className="relative py-0.5">
                    <div className="absolute inset-0 flex items-center" aria-hidden="true">
                      <span className="w-full border-t border-dashed border-ink/30" />
                    </div>
                    <div className="relative flex justify-center text-xs">
                      <span className="bg-card px-2.5 text-muted-foreground">或一键体验</span>
                    </div>
                  </div>
                )}

                {!isShowcaseMode && demoEnabled && (
                  <DemoLoginSection
                    loginUrl={demoLoginUrl}
                    personas={capabilities?.auth?.demo_personas}
                    allowedHosts={capabilities?.auth?.demo_allowed_hosts}
                    onLoggedIn={() => void navigate(returnTo, { replace: true })}
                  />
                )}
              </div>
            )}

            {!checkingSession &&
              unsupportedMethods.length > 0 &&
              (!hasInteractiveMethod ? (
                <div className="rounded-lg border-[1.25px] border-ink/70 bg-hl-peach/35 px-3.5 py-3 text-sm text-ink">
                  以下登录方式暂不支持在当前网页直接使用：
                  <code className="ml-1 font-mono text-xs">
                    {unsupportedMethods.map((m) => m.id).join('、')}
                  </code>
                </div>
              ) : (
                <p className="pt-1 text-xs text-muted-foreground">
                  另有暂不支持在当前网页直接使用的登录方式：
                  <code className="ml-1 font-mono text-xs text-ink-secondary">
                    {unsupportedMethods.map((m) => m.id).join('、')}
                  </code>
                </p>
              ))}
          </CardContent>
        </Card>

        <p className="ori-fade-up text-center text-xs text-muted-foreground">
          Ori · 折羽短链工作台
        </p>
      </div>
    </div>
  );

  return (
    <div className="relative flex min-h-screen flex-col items-center justify-center overflow-hidden bg-paper-dots px-4 py-10 sm:px-6">
      {isShowcaseMode ? (
        <div className="relative z-10 mx-auto grid w-full max-w-[900px] grid-cols-1 items-center gap-8 lg:grid-cols-[minmax(0,1fr)_420px] lg:gap-12">
          <ShowcaseIntro />
          {loginCard}
        </div>
      ) : (
        loginCard
      )}
    </div>
  );
}
