import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { authKeys, type MeResponse, type Role } from '@/features/auth/api';
import { apiRequest } from '@/lib/api-client';
import { DEFAULT_ORG_LINK_QUOTA } from '@/lib/constants';
import { broadcastAuthSessionChanged } from '@/lib/auth-broadcast';
import { ENDPOINTS } from '@/lib/endpoints';

export type InvitationStatus = 'pending' | 'accepted' | 'revoked' | 'expired';

export interface Member {
  user_id: number;
  email: string;
  name: string;
  role: Role;
  joined_at: string;
}

export interface Invitation {
  id: number;
  email: string;
  role: Role;
  status: InvitationStatus;
  invited_by?: number;
  created_at: string;
  expires_at?: string;
  accepted_at?: string;
  revoked_at?: string;
}

export interface CreatedInvitation extends Invitation {
  invite_token: string;
}

export interface InvitationPreview {
  organization_id?: number;
  organization_name: string;
  role: Role;
  requires_email: boolean;
  masked_email?: string;
  expires_at?: string;
  expired: boolean;
  already_accepted_by_me?: boolean;
}

export interface AcceptInvitationResponse {
  organization_id: number;
  organization_name: string;
  role: Role;
  already_member: boolean;
}

export const memberKeys = {
  members: (orgId: number) => ['orgs', orgId, 'members'] as const,
  invitations: (orgId: number) => ['orgs', orgId, 'invitations'] as const,
};

export const invitationAcceptKeys = {
  preview: (token: string) => ['invitations', 'preview', token] as const,
};

export function useMembers(orgId: number, enabled = true) {
  return useQuery({
    queryKey: memberKeys.members(orgId),
    queryFn: async ({ signal }) => {
      const res = await apiRequest<{ items: Member[] }>(ENDPOINTS.members.list, { orgId, signal });
      return res.items;
    },
    enabled,
  });
}

export function useUpdateMemberRole(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ userId, role }: { userId: number; role: Role }) =>
      apiRequest<Member>(ENDPOINTS.members.detail(userId), {
        method: 'PATCH',
        orgId,
        body: { role },
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: memberKeys.members(orgId) });
      // 若修改的是当前用户自己的角色，刷新 /me 让侧边栏与按钮权限同步更新。
      void queryClient.invalidateQueries({ queryKey: authKeys.me });
      broadcastAuthSessionChanged();
    },
  });
}

export function useRemoveMember(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (userId: number) =>
      apiRequest<void>(ENDPOINTS.members.detail(userId), {
        method: 'DELETE',
        orgId,
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: memberKeys.members(orgId) });
      void queryClient.invalidateQueries({ queryKey: authKeys.me });
      broadcastAuthSessionChanged();
    },
  });
}

export function useInvitations(orgId: number) {
  return useQuery({
    queryKey: memberKeys.invitations(orgId),
    queryFn: async ({ signal }) => {
      const res = await apiRequest<{ items: Invitation[] }>(ENDPOINTS.invitations.listCreate, {
        orgId,
        signal,
      });
      return res.items;
    },
  });
}

export function useCreateInvitation(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (payload: { email?: string; role: Role; expires_at?: string }) =>
      apiRequest<CreatedInvitation>(ENDPOINTS.invitations.listCreate, {
        method: 'POST',
        orgId,
        body: payload,
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: memberKeys.invitations(orgId) });
    },
  });
}

export function useRevokeInvitation(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: number) =>
      apiRequest<void>(ENDPOINTS.invitations.detail(id), {
        method: 'DELETE',
        orgId,
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: memberKeys.invitations(orgId) });
    },
  });
}

export function useInvitationPreview(token: string) {
  return useQuery({
    queryKey: invitationAcceptKeys.preview(token),
    queryFn: ({ signal }) =>
      apiRequest<InvitationPreview>(ENDPOINTS.invitations.preview, {
        method: 'POST',
        body: { token },
        signal,
        skipAuthRedirect: true,
      }),
    enabled: token.trim().length > 0,
    retry: false,
  });
}

export function useAcceptInvitation() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (token: string) =>
      apiRequest<AcceptInvitationResponse>(ENDPOINTS.invitations.accept, {
        method: 'POST',
        body: { token },
        skipAuthRedirect: true,
      }),
    onSuccess: (accepted) => {
      /*
        先同步把新加入的组织写入 authKeys.me 缓存，再触发后台 invalidate 校准。
        避免立即跳转 /orgs/:orgId/links 时，OrgRouteGuard 读到旧 /me 缓存弹回 /onboarding 或其他组织。
      */
      queryClient.setQueryData<MeResponse>(authKeys.me, (prev) => {
        if (!prev) return prev;
        if (prev.organizations.some((o) => o.id === accepted.organization_id)) return prev;
        return {
          ...prev,
          organizations: [
            ...prev.organizations,
            {
              id: accepted.organization_id,
              name: accepted.organization_name,
              role: accepted.role,
              link_usage: 0,
              link_quota: DEFAULT_ORG_LINK_QUOTA,
            },
          ],
        };
      });
      void queryClient.invalidateQueries({ queryKey: authKeys.me });
      broadcastAuthSessionChanged();
    },
  });
}
