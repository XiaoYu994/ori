import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { apiRequest } from '@/lib/api-client';
import { ENDPOINTS } from '@/lib/endpoints';
import type { components } from '@/lib/openapi.generated';

export type DomainStatus = components['schemas']['DomainStatus'];
export type CustomDomain = components['schemas']['DomainResponse'];
export type ListDomainsResponse = components['schemas']['ListDomainsResponse'];
export type CreateDomainRequest = components['schemas']['CreateDomainRequest'];

export const domainKeys = {
  all: (orgId: number) => ['orgs', orgId, 'domains'] as const,
  list: (orgId: number) => ['orgs', orgId, 'domains', 'list'] as const,
};

export function fetchDomains(orgId: number, signal?: AbortSignal): Promise<CustomDomain[]> {
  return apiRequest<ListDomainsResponse>(ENDPOINTS.domains.listCreate, { orgId, signal }).then(
    (res) => res.items,
  );
}

export function useDomains(orgId: number, enabled = true) {
  return useQuery({
    queryKey: domainKeys.list(orgId),
    queryFn: ({ signal }) => fetchDomains(orgId, signal),
    enabled: enabled && orgId > 0,
  });
}

export function useCreateDomain(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ host, idempotencyKey }: { host: string; idempotencyKey?: string }) =>
      apiRequest<CustomDomain>(ENDPOINTS.domains.listCreate, {
        method: 'POST',
        orgId,
        body: { host } satisfies CreateDomainRequest,
        idempotencyKey,
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: domainKeys.list(orgId) });
    },
  });
}

export function useVerifyDomain(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: number) =>
      apiRequest<CustomDomain>(ENDPOINTS.domains.verify(id), {
        method: 'POST',
        orgId,
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: domainKeys.list(orgId) });
    },
  });
}

export function useDeleteDomain(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ id, force = false }: { id: number; force?: boolean }) =>
      apiRequest<void>(ENDPOINTS.domains.detail(id, force), {
        method: 'DELETE',
        orgId,
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: domainKeys.list(orgId) });
      // links/api 依赖 domainKeys，此处保持前缀字面量避免跨领域循环依赖（由 domain-cache-contract.test.tsx 守门对齐 linkKeys.all）。
      void queryClient.invalidateQueries({ queryKey: ['orgs', orgId, 'links'] });
    },
  });
}
