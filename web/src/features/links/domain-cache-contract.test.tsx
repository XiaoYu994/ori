import type { ReactNode } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, renderHook } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { domainKeys, useDeleteDomain } from '@/features/domains/api';
import { ENDPOINTS } from '@/lib/endpoints';
import { linkKeys } from './api';

describe('domains -> links cache invalidation contract', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('invalidates linkKeys.all(orgId) and all nested link queries when a domain is deleted', async () => {
    const orgId = 7;
    const otherOrgId = 8;

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      if (String(input) === ENDPOINTS.domains.detail(12, true) && init?.method === 'DELETE') {
        return new Response(null, { status: 204 });
      }
      throw new Error(`unexpected fetch: ${init?.method ?? 'GET'} ${String(input)}`);
    });

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    });
    const listKey = linkKeys.list(orgId, 'id', '', '');
    const detailKey = linkKeys.detail(orgId, 'launch', 12);
    const otherOrgListKey = linkKeys.list(otherOrgId, 'id', '', '');

    queryClient.setQueryData(domainKeys.list(orgId), []);
    queryClient.setQueryData(listKey, { pages: [], pageParams: [] });
    queryClient.setQueryData(detailKey, { code: 'launch' });
    queryClient.setQueryData(otherOrgListKey, { pages: [], pageParams: [] });

    const invalidateSpy = vi.spyOn(queryClient, 'invalidateQueries');

    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );

    const { result } = renderHook(() => useDeleteDomain(orgId), { wrapper });

    await act(async () => {
      await result.current.mutateAsync({ id: 12, force: true });
    });

    // 确保 domains/api.ts 内联前缀与 linkKeys.all(orgId) 保持严格契约一致。
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: domainKeys.list(orgId) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: linkKeys.all(orgId) });
    expect(queryClient.getQueryState(listKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(detailKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(otherOrgListKey)?.isInvalidated).toBe(false);
  });
});
