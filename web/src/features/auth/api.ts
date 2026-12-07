import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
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

export interface AuthCapabilities {
  demo: boolean;
  demo_personas?: DemoPersonaDescriptor[];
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
    onSuccess: () => {
      // 清掉登录页缓存的 401 状态，让目标页守卫用新 ori_session 拉取最新会话，避免双重跳转竞态。
      queryClient.removeQueries({ queryKey: authKeys.me });
      broadcastAuthSessionChanged();
    },
  });
}

export function useSendPhoneOTP() {
  return useMutation({
    mutationFn: ({ url, phone }: { url: string; phone: string }) =>
      apiRequest<SendOTPResponse>(url, {
        method: 'POST',
        body: { phone },
        skipAuthRedirect: true,
      }),
  });
}

export function useVerifyPhoneOTP() {
  return useVerifyOTPMutation<{ url: string; phone: string; code: string }>(({ phone, code }) => ({
    phone,
    code,
  }));
}

export function useSendEmailOTP() {
  return useMutation({
    mutationFn: ({ url, email }: { url: string; email: string }) =>
      apiRequest<SendOTPResponse>(url, {
        method: 'POST',
        body: { email },
        skipAuthRedirect: true,
      }),
  });
}

export function useVerifyEmailOTP() {
  return useVerifyOTPMutation<{ url: string; email: string; code: string }>(({ email, code }) => ({
    email,
    code,
  }));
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
      queryClient.removeQueries({ queryKey: authKeys.me });
      broadcastAuthSessionChanged();
    },
  });
}
