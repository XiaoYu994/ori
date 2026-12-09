import { type QueryClient, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { APIError, apiRequest } from '@/lib/api-client';
import { broadcastAuthLogout, broadcastAuthSessionChanged } from '@/lib/auth-broadcast';
import { ENDPOINTS } from '@/lib/endpoints';
import { setLastOrgId } from '@/lib/last-org';

export type Role = 'owner' | 'admin' | 'member' | 'viewer';

export type DemoRole = 'owner' | 'admin' | 'member';

export type AuthFlowKind = 'redirect' | 'phone_otp' | 'email_otp' | 'demo' | (string & {});

export interface DemoPersonaDescriptor {
  role: DemoRole;
  email: string;
  name: string;
  description?: string;
}

export type RegistrationMode = 'open' | 'invite_only';

export interface AuthCapabilities {
  demo: boolean;
  demo_personas?: DemoPersonaDescriptor[];
  demo_allowed_hosts?: string[];
  registration_mode?: RegistrationMode;
  allow_org_create?: boolean;
}

export interface AuthMethodDescriptor {
  id: string;
  kind: AuthFlowKind;
  login_url?: string;
  link_url?: string;
  send_code_url?: string;
  verify_code_url?: string;
  bind_url?: string;
}

export interface SendOTPResponse {
  expires_in: number;
  cooldown_seconds: number;
}

export interface OTPLoginResponse {
  user: UserSummary;
  expires_at: string;
}

export interface FeatureCapabilities {
  analytics: boolean;
  webhooks: boolean;
  risk_scan: boolean;
  email: boolean;
  events: boolean;
  domains?: boolean;
  mcp?: boolean;
}

export interface Capabilities {
  auth_methods: AuthMethodDescriptor[];
  features: FeatureCapabilities;
  auth?: AuthCapabilities;
  public_base_url?: string;
}

export interface UserSummary {
  id: number;
  email: string;
  name: string;
}

export interface OrgMembership {
  id: number;
  name: string;
  role: Role;
  link_usage: number;
  link_quota: number;
}

export interface MeResponse {
  user: UserSummary;
  expires_at: string;
  organizations: OrgMembership[];
}

export const authKeys = {
  capabilities: ['capabilities'] as const,
  me: ['auth', 'me'] as const,
};

// 清除所有与当前登录账号/组织绑定的查询缓存，仅保留公开的 capabilities（可选保留刚刷新的 auth/me）。
export function clearAuthenticatedQueries(
  queryClient: QueryClient,
  opts?: { preserveMe?: boolean },
): void {
  queryClient.removeQueries({
    predicate: (query) => {
      const [root, sub] = query.queryKey;
      if (root === authKeys.capabilities[0]) return false;
      if (opts?.preserveMe && root === authKeys.me[0] && sub === authKeys.me[1]) {
        return false;
      }
      return true;
    },
  });
}

export function fetchCapabilities(signal?: AbortSignal): Promise<Capabilities> {
  return apiRequest<Capabilities>(ENDPOINTS.capabilities, {
    signal,
    skipAuthRedirect: true,
  });
}

export function fetchMe(signal?: AbortSignal): Promise<MeResponse> {
  return apiRequest<MeResponse>(ENDPOINTS.auth.me, {
    signal,
    skipAuthRedirect: true,
  });
}

export function postLogout(): Promise<void> {
  return apiRequest<void>(ENDPOINTS.auth.logout, {
    method: 'POST',
    skipAuthRedirect: true,
  });
}

export function useCapabilities(enabled = true) {
  return useQuery({
    queryKey: authKeys.capabilities,
    queryFn: ({ signal }) => fetchCapabilities(signal),
    staleTime: 5 * 60_000,
    enabled,
  });
}

// 读取后端配置的公开短链跳转域名；未配置或加载中时返回 undefined（调用方自动回退当前 origin）。
export function usePublicBaseUrl(): string | undefined {
  const { data } = useCapabilities();
  return data?.public_base_url;
}

// 报告后端是否启用了 Webhook 管理（配置了 WEBHOOK_SECRET_KEY）。
export function useWebhooksEnabled(enabled = true): boolean {
  const { data } = useCapabilities(enabled);
  return Boolean(data?.features.webhooks);
}

// 报告后端是否启用了点击统计（FEATURE_ANALYTICS）；加载中或能力接口异常时保守返回 false，避免统计关闭时首屏闪烁。
export function useAnalyticsEnabled(): boolean {
  const { data } = useCapabilities();
  return Boolean(data?.features.analytics);
}

// 报告后端是否启用了异步邀请邮件（SMTP_HOST）；加载中或能力接口异常时保守返回 false。
export function useEmailEnabled(enabled = true): boolean {
  const { data } = useCapabilities(enabled);
  return Boolean(data?.features.email);
}

// 报告后端是否启用了跨副本 SSE 实时事件流（配置了 REDIS_URL）。
export function useEventsEnabled(enabled = true): boolean {
  const { data } = useCapabilities(enabled);
  return Boolean(data?.features.events);
}

// 报告后端是否启用了自定义品牌域名管理模块。
export function useDomainsEnabled(enabled = true): boolean {
  const { data } = useCapabilities(enabled);
  return Boolean(data?.features.domains);
}

// 报告后端是否启用了远程 Streamable HTTP MCP 接入点。
export function useMCPEnabled(enabled = true): boolean {
  const { data } = useCapabilities(enabled);
  return Boolean(data?.features.mcp);
}

// 报告后端是否开启了公开演示模式（DEMO_MODE=true）。
export function useDemoModeEnabled(enabled = true): boolean {
  const { data } = useCapabilities(enabled);
  return Boolean(data?.auth?.demo);
}

// 报告当前服务端是否允许用户自助创建新组织；未下发字段时默认 true 以兼容旧版能力响应。
export function useAllowOrgCreate(enabled = true): boolean {
  const { data } = useCapabilities(enabled);
  return data?.auth?.allow_org_create ?? true;
}

// 返回演示沙盒允许创建跳转的目标域名白名单（未启用或未下发时为空数组）。
export function useDemoAllowedHosts(enabled = true): string[] {
  const { data } = useCapabilities(enabled);
  return data?.auth?.demo_allowed_hosts ?? [];
}

// 判断当前登录账号是否属于后端宣告的演示角色账号。
export function useIsDemoUser(userEmail?: string, enabled = true): boolean {
  const { data } = useCapabilities(enabled);
  const normalized = userEmail?.trim().toLowerCase();
  if (!normalized || !data?.auth?.demo_personas) {
    return false;
  }
  return data.auth.demo_personas.some((p) => p.email.trim().toLowerCase() === normalized);
}

export function isMeUnauthenticatedError(error: unknown): boolean {
  return error instanceof APIError && (error.status === 401 || error.status === 404);
}

export function useMe() {
  return useQuery({
    queryKey: authKeys.me,
    queryFn: ({ signal }) => fetchMe(signal),
    staleTime: 60_000,
  });
}

export function useLogout() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: postLogout,
    onSuccess: () => {
      setLastOrgId(null);
      queryClient.clear();
      broadcastAuthLogout();
    },
  });
}

function useVerifyOTPMutation<TVars extends { url: string }>(
  buildBody: (vars: TVars) => Record<string, string>,
) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (vars: TVars) =>
      apiRequest<OTPLoginResponse>(vars.url, {
        method: 'POST',
        body: buildBody(vars),
        skipAuthRedirect: true,
      }),
    onSuccess: (data) => {
      const prevUserId = queryClient.getQueryData<MeResponse>(authKeys.me)?.user.id;
      if (prevUserId !== undefined && prevUserId !== data.user.id) {
        setLastOrgId(null);
      }
      // 彻底清除旧账号的会话、个人凭据与组织缓存，避免同浏览器切换账号时串显旧数据。
      clearAuthenticatedQueries(queryClient);
      broadcastAuthSessionChanged();
    },
  });
}

export function useSendPhoneOTP() {
  return useMutation({
    mutationFn: ({
      url,
      phone,
      inviteToken,
    }: {
      url: string;
      phone: string;
      inviteToken?: string;
    }) =>
      apiRequest<SendOTPResponse>(url, {
        method: 'POST',
        body: inviteToken ? { phone, invite_token: inviteToken } : { phone },
        skipAuthRedirect: true,
      }),
  });
}

export function useVerifyPhoneOTP() {
  return useVerifyOTPMutation<{ url: string; phone: string; code: string; inviteToken?: string }>(
    ({ phone, code, inviteToken }) => {
      const body: Record<string, string> = { phone, code };
      if (inviteToken) {
        body.invite_token = inviteToken;
      }
      return body;
    },
  );
}

export function useSendEmailOTP() {
  return useMutation({
    mutationFn: ({
      url,
      email,
      inviteToken,
    }: {
      url: string;
      email: string;
      inviteToken?: string;
    }) =>
      apiRequest<SendOTPResponse>(url, {
        method: 'POST',
        body: inviteToken ? { email, invite_token: inviteToken } : { email },
        skipAuthRedirect: true,
      }),
  });
}

export function useVerifyEmailOTP() {
  return useVerifyOTPMutation<{ url: string; email: string; code: string; inviteToken?: string }>(
    ({ email, code, inviteToken }) => {
      const body: Record<string, string> = { email, code };
      if (inviteToken) {
        body.invite_token = inviteToken;
      }
      return body;
    },
  );
}

export function useDemoLogin() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ url = ENDPOINTS.auth.demoLogin, role }: { url?: string; role: DemoRole }) =>
      apiRequest<OTPLoginResponse>(url, {
        method: 'POST',
        body: { role },
        skipAuthRedirect: true,
      }),
    onSuccess: () => {
      setLastOrgId(null);
      clearAuthenticatedQueries(queryClient);
      broadcastAuthSessionChanged();
    },
  });
}
