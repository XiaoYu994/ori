import { type QueryClient, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { authKeys, type MeResponse, type Role } from '@/features/auth/api';
import { apiRequest } from '@/lib/api-client';
import { broadcastAuthSessionChanged } from '@/lib/auth-broadcast';
import { DEFAULT_ORG_LINK_QUOTA } from '@/lib/constants';
import { ENDPOINTS } from '@/lib/endpoints';
import { setLastOrgId } from '@/lib/last-org';

export interface CreatedOrg {
  id: number;
  name: string;
  role: Role;
  created_at: string;
}

export type CreateOrgInput = string | { name: string; idempotencyKey?: string };

export function postCreateOrg(input: CreateOrgInput): Promise<CreatedOrg> {
  const name = typeof input === 'string' ? input : input.name;
  const idempotencyKey = typeof input === 'string' ? undefined : input.idempotencyKey;
  return apiRequest<CreatedOrg>(ENDPOINTS.orgs.listCreate, {
    method: 'POST',
    body: { name },
    idempotencyKey,
  });
}

export function useCreateOrg() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (input: CreateOrgInput) => postCreateOrg(input),
    onSuccess: (created) => {
      /*
        先同步把新组织写入 authKeys.me 缓存，再触发后台 invalidate 校准。
        这样随后立刻跳转到新组织页面时，路由守卫能瞬间认出新组织，不会闪回旧组织。
      */
      queryClient.setQueryData<MeResponse>(authKeys.me, (prev) => {
        if (!prev) return prev;
        if (prev.organizations.some((o) => o.id === created.id)) return prev;
        return {
          ...prev,
          organizations: [
            ...prev.organizations,
            {
              id: created.id,
              name: created.name,
              role: created.role,
              link_usage: 0,
              link_quota: DEFAULT_ORG_LINK_QUOTA,
            },
          ],
        };
      });
      setLastOrgId(created.id);
      void queryClient.invalidateQueries({ queryKey: authKeys.me });
      broadcastAuthSessionChanged();
    },
  });
}

interface OrgMemberSummary {
  user_id: number;
  role: Role;
}

export function useOrgOwnerCount(orgId: number, enabled: boolean) {
  return useQuery({
    queryKey: ['orgs', orgId, 'owner-count'] as const,
    queryFn: async ({ signal }) => {
      const res = await apiRequest<{ items: OrgMemberSummary[] }>(ENDPOINTS.members.list, {
        orgId,
        signal,
      });
      return res.items.filter((item) => item.role === 'owner').length;
    },
    enabled,
    staleTime: 0,
  });
}

export function useUpdateOrg(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (name: string) =>
      apiRequest<CreatedOrg>(ENDPOINTS.orgs.current, {
        method: 'PATCH',
        orgId,
        body: { name },
      }),
    onSuccess: (updated) => {
      queryClient.setQueryData<MeResponse>(authKeys.me, (prev) => {
        if (!prev) return prev;
        return {
          ...prev,
          organizations: prev.organizations.map((o) =>
            o.id === orgId ? { ...o, name: updated.name } : o,
          ),
        };
      });
      void queryClient.invalidateQueries({ queryKey: authKeys.me });
      broadcastAuthSessionChanged();
    },
  });
}

function finalizeOrgRemoval(queryClient: QueryClient, orgId: number): void {
  let nextOrgId: number | null = null;
  queryClient.setQueryData<MeResponse>(authKeys.me, (prev) => {
    if (!prev) return prev;
    const remaining = prev.organizations.filter((o) => o.id !== orgId);
    nextOrgId = remaining[0]?.id ?? null;
    return {
      ...prev,
      organizations: remaining,
    };
  });
  setLastOrgId(nextOrgId);
  queryClient.removeQueries({ queryKey: ['orgs', orgId] });
  void queryClient.invalidateQueries({ queryKey: authKeys.me });
  broadcastAuthSessionChanged();
}

export function useLeaveOrg(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: () =>
      apiRequest<void>(ENDPOINTS.orgs.leave, {
        method: 'POST',
        orgId,
      }),
    onSuccess: () => {
      finalizeOrgRemoval(queryClient, orgId);
    },
  });
}

export function useDeleteOrg(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (confirmName: string) =>
      apiRequest<void>(ENDPOINTS.orgs.current, {
        method: 'DELETE',
        orgId,
        body: { confirm_name: confirmName },
      }),
    onSuccess: () => {
      finalizeOrgRemoval(queryClient, orgId);
    },
  });
}
