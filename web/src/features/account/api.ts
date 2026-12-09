import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { authKeys } from '@/features/auth/api';
import { APIError, apiRequest, notifyUnauthorized } from '@/lib/api-client';
import { broadcastAuthSessionChanged } from '@/lib/auth-broadcast';
import { ENDPOINTS } from '@/lib/endpoints';

export interface AccountUserProfile {
  id: number;
  email: string;
  name: string;
}

export interface AccountIdentity {
  id: number;
  provider: string;
  issuer: string;
  label: string;
  email: string;
  email_verified: boolean;
  created_at: string;
}

export interface AccountIdentitiesResponse {
  items: AccountIdentity[];
}

export interface AccountSession {
  id: number;
  device: string;
  os: string;
  browser: string;
  last_ip: string;
  current: boolean;
  created_at: string;
  last_seen_at: string;
  expires_at: string;
}

export interface AccountSessionsResponse {
  items: AccountSession[];
}

export interface UpdateProfileResponse {
  user: AccountUserProfile;
}

export interface StartOAuthLinkResponse {
  authorize_url: string;
}

export interface BindIdentityResponse {
  identity: AccountIdentity;
  already_bound: boolean;
}

export interface RevokeOtherSessionsResponse {
  revoked_count: number;
}

export const accountKeys = {
  identitiesRoot: ['account', 'identities'] as const,
  identities: (userId?: number) =>
    userId !== undefined
      ? (['account', 'identities', userId] as const)
      : (['account', 'identities'] as const),
  sessionsRoot: ['account', 'sessions'] as const,
  sessions: (userId?: number) =>
    userId !== undefined
      ? (['account', 'sessions', userId] as const)
      : (['account', 'sessions'] as const),
};

// 将外部浏览器整页跳转收口为可替换对象，方便单测验证 OAuth 授权地址跳转。
export const externalNavigation = {
  assign(url: string): void {
    window.location.assign(url);
  },
};

export function useAccountIdentities(userId?: number) {
  return useQuery({
    queryKey: accountKeys.identities(userId),
    queryFn: ({ signal }) =>
      apiRequest<AccountIdentitiesResponse>(ENDPOINTS.account.identities, { signal }),
    select: (res) => res.items,
    enabled: userId !== undefined,
  });
}

export function useAccountSessions(userId?: number) {
  return useQuery({
    queryKey: accountKeys.sessions(userId),
    queryFn: ({ signal }) =>
      apiRequest<AccountSessionsResponse>(ENDPOINTS.account.sessions, { signal }),
    select: (res) => res.items,
    enabled: userId !== undefined,
  });
}

export function useUpdateProfile() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (name: string) =>
      apiRequest<UpdateProfileResponse>(ENDPOINTS.account.profile, {
        method: 'PATCH',
        body: { name },
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: authKeys.me });
    },
  });
}

export function useStartOAuthLink() {
  return useMutation({
    mutationFn: (linkUrl: string) =>
      apiRequest<StartOAuthLinkResponse>(linkUrl, {
        method: 'POST',
      }),
  });
}

async function bindOTPRequest<T>(url: string, body: Record<string, string>): Promise<T> {
  try {
    return await apiRequest<T>(url, {
      method: 'POST',
      body,
      skipAuthRedirect: true,
    });
  } catch (err) {
    // /bind 端点的验证码错误返回 401 OTP_INVALID；仅在真正会话失效时触发全局登出跳回登录页。
    if (err instanceof APIError && err.status === 401 && err.code !== 'OTP_INVALID') {
      notifyUnauthorized();
    }
    throw err;
  }
}

export function useBindEmailOTP() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ url, email, code }: { url: string; email: string; code: string }) =>
      bindOTPRequest<BindIdentityResponse>(url, { email, code }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: accountKeys.identitiesRoot });
      void queryClient.invalidateQueries({ queryKey: authKeys.me });
    },
  });
}

export function useBindPhoneOTP() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ url, phone, code }: { url: string; phone: string; code: string }) =>
      bindOTPRequest<BindIdentityResponse>(url, { phone, code }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: accountKeys.identitiesRoot });
      void queryClient.invalidateQueries({ queryKey: authKeys.me });
    },
  });
}

export function useUnlinkIdentity() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: number) =>
      apiRequest<void>(ENDPOINTS.account.identityDetail(id), {
        method: 'DELETE',
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: accountKeys.identitiesRoot });
      void queryClient.invalidateQueries({ queryKey: authKeys.me });
      broadcastAuthSessionChanged();
    },
  });
}

export function useRevokeSession() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: number) =>
      apiRequest<void>(ENDPOINTS.account.sessionDetail(id), {
        method: 'DELETE',
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: accountKeys.sessionsRoot });
    },
  });
}

export function useRevokeOtherSessions() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: () =>
      apiRequest<RevokeOtherSessionsResponse>(ENDPOINTS.account.sessions, {
        method: 'DELETE',
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: accountKeys.sessionsRoot });
    },
  });
}
