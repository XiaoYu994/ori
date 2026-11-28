import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { authKeys } from '@/features/auth/api';
import { apiRequest } from '@/lib/api-client';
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
  identities: ['account', 'identities'] as const,
  sessions: ['account', 'sessions'] as const,
};

// 将外部浏览器整页跳转收口为可替换对象，方便单测验证 OAuth 授权地址跳转。
export const externalNavigation = {
  assign(url: string): void {
    window.location.assign(url);
  },
};

export function useAccountIdentities() {
  return useQuery({
    queryKey: accountKeys.identities,
    queryFn: ({ signal }) =>
      apiRequest<AccountIdentitiesResponse>(ENDPOINTS.account.identities, { signal }),
    select: (res) => res.items,
  });
}

export function useAccountSessions() {
  return useQuery({
    queryKey: accountKeys.sessions,
    queryFn: ({ signal }) =>
      apiRequest<AccountSessionsResponse>(ENDPOINTS.account.sessions, { signal }),
    select: (res) => res.items,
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

export function useBindEmailOTP() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ url, email, code }: { url: string; email: string; code: string }) =>
      apiRequest<BindIdentityResponse>(url, {
        method: 'POST',
        body: { email, code },
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: accountKeys.identities });
      void queryClient.invalidateQueries({ queryKey: authKeys.me });
    },
  });
}

export function useBindPhoneOTP() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ url, phone, code }: { url: string; phone: string; code: string }) =>
      apiRequest<BindIdentityResponse>(url, {
        method: 'POST',
        body: { phone, code },
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: accountKeys.identities });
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
      void queryClient.invalidateQueries({ queryKey: accountKeys.identities });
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
      void queryClient.invalidateQueries({ queryKey: accountKeys.sessions });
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
      void queryClient.invalidateQueries({ queryKey: accountKeys.sessions });
    },
  });
}
