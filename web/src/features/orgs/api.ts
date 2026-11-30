import { useMutation, useQueryClient } from '@tanstack/react-query';
import { authKeys, type MeResponse, type Role } from '@/features/auth/api';
import { apiRequest } from '@/lib/api-client';
import { DEFAULT_ORG_LINK_QUOTA } from '@/lib/constants';
import { broadcastAuthSessionChanged } from '@/lib/auth-broadcast';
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
