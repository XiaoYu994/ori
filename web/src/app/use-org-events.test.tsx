import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { renderHook, waitFor } from '@testing-library/react';
import { toast } from 'sonner';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { auditKeys } from '@/features/audit/api';
import { authKeys } from '@/features/auth/api';
import { domainKeys } from '@/features/domains/api';
import { type ListLinksResponse, linkImportKeys, linkKeys } from '@/features/links/api';
import { overviewKeys } from '@/features/overview/api';
import { webhookKeys } from '@/features/webhooks/api';
import { useOrgEvents } from './use-org-events';

function streamFromEvents(frames: string[]): Response {
  const encoder = new TextEncoder();
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const frame of frames) {
        controller.enqueue(encoder.encode(frame));
      }
      // 保持流开启避免测试里立刻进入指数退避重连循环。
    },
  });
  return new Response(stream, {
    status: 200,
    headers: { 'Content-Type': 'text/event-stream' },
  });
}

describe('useOrgEvents', () => {
  beforeEach(() => {
    vi.restoreAllMocks();
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      value: 'visible',
    });
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('does not connect when events capability is disabled', () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');
    const queryClient = new QueryClient();

    renderHook(() => useOrgEvents(4, false), {
      wrapper: ({ children }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      ),
    });

    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('patches banned link cache, invalidates affected queries, and emits subtle warning toast', async () => {
    const queryClient = new QueryClient();
    const listKey = linkKeys.list(4, 'id', '', '');
    const detailKey = linkKeys.detail(4, 'bad01');

    queryClient.setQueryData(listKey, {
      pages: [
        {
          items: [
            {
              code: 'bad01',
              url: 'https://evil.example',
              status: 'active',
              created_at: '2026-11-28T00:00:00Z',
            },
          ],
        } satisfies ListLinksResponse,
      ],
      pageParams: [undefined],
    });
    queryClient.setQueryData(detailKey, {
      code: 'bad01',
      url: 'https://evil.example',
      status: 'active',
      created_at: '2026-11-28T00:00:00Z',
    });

    const invalidateSpy = vi.spyOn(queryClient, 'invalidateQueries');
    const warnToastSpy = vi.spyOn(toast, 'warning').mockImplementation(() => '');

    const evt = {
      id: '100-abc',
      type: 'link.risk_scan.banned',
      resource_type: 'link',
      resource_id: 'bad01',
      summary: '短链 bad01 因 phishing 被风控封禁',
      occurred_at: '2026-11-28T12:00:00Z',
      data: { code: 'bad01', ban_reason: 'phishing', source: 'risk' },
    };

    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      streamFromEvents([
        `id: 100-abc\nevent: link.risk_scan.banned\ndata: ${JSON.stringify(evt)}\n\n`,
      ]),
    );

    renderHook(() => useOrgEvents(4, true), {
      wrapper: ({ children }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      ),
    });

    await waitFor(() => {
      expect(warnToastSpy).toHaveBeenCalledWith('短链 bad01 因 phishing 被风控封禁');
    });

    const updatedDetail = queryClient.getQueryData<{ status: string; ban_reason?: string }>(
      detailKey,
    );
    expect(updatedDetail?.status).toBe('banned');
    expect(updatedDetail?.ban_reason).toBe('phishing');

    const updatedList = queryClient.getQueryData<{ pages: Array<ListLinksResponse> }>(listKey);
    expect(updatedList?.pages[0]?.items[0]?.status).toBe('banned');

    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: linkKeys.all(4) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: auditKeys.all(4) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: overviewKeys.all(4) });
  });

  it('patches only the matching domain on link.risk_scan.banned when same code exists across domains', async () => {
    const queryClient = new QueryClient();
    const listKey = linkKeys.list(4, 'id', '', '');
    const defaultDetail5 = linkKeys.detail(4, 'promo');
    const defaultDetail6 = linkKeys.detail(4, 'promo', 0);
    const customDetail6 = linkKeys.detail(4, 'promo', 42);

    queryClient.setQueryData(listKey, {
      pages: [
        {
          items: [
            {
              code: 'promo',
              url: 'https://default.example',
              status: 'active',
              created_at: '2026-11-28T00:00:00Z',
            },
            {
              code: 'promo',
              domain_id: 42,
              domain_host: 'go.acme.com',
              url: 'https://evil.example',
              status: 'active',
              created_at: '2026-11-28T00:00:00Z',
            },
          ],
        } satisfies ListLinksResponse,
      ],
      pageParams: [undefined],
    });
    queryClient.setQueryData(defaultDetail5, {
      code: 'promo',
      url: 'https://default.example',
      status: 'active',
      created_at: '2026-11-28T00:00:00Z',
    });
    queryClient.setQueryData(defaultDetail6, {
      code: 'promo',
      url: 'https://default.example',
      status: 'active',
      created_at: '2026-11-28T00:00:00Z',
    });
    queryClient.setQueryData(customDetail6, {
      code: 'promo',
      domain_id: 42,
      domain_host: 'go.acme.com',
      url: 'https://evil.example',
      status: 'active',
      created_at: '2026-11-28T00:00:00Z',
    });

    const warnToastSpy = vi.spyOn(toast, 'warning').mockImplementation(() => '');
    const evt = {
      id: '100-domain',
      type: 'link.risk_scan.banned',
      resource_type: 'link',
      resource_id: 'promo',
      summary: '短链 go.acme.com/promo 因 malware 被风控封禁',
      occurred_at: '2026-11-28T12:00:00Z',
      data: {
        code: 'promo',
        domain_id: 42,
        domain_host: 'go.acme.com',
        ban_reason: 'malware',
        source: 'risk',
      },
    };

    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      streamFromEvents([
        `id: 100-domain\nevent: link.risk_scan.banned\ndata: ${JSON.stringify(evt)}\n\n`,
      ]),
    );

    renderHook(() => useOrgEvents(4, true), {
      wrapper: ({ children }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      ),
    });

    await waitFor(() => {
      expect(warnToastSpy).toHaveBeenCalledWith(evt.summary);
    });

    expect(queryClient.getQueryData<{ status: string }>(customDetail6)?.status).toBe('banned');
    expect(queryClient.getQueryData<{ status: string }>(defaultDetail6)?.status).toBe('active');
    expect(queryClient.getQueryData<{ status: string }>(defaultDetail5)?.status).toBe('active');

    const updatedList = queryClient.getQueryData<{ pages: Array<ListLinksResponse> }>(listKey);
    expect(updatedList?.pages[0]?.items[0]?.status).toBe('active');
    expect(updatedList?.pages[0]?.items[1]?.status).toBe('banned');
    expect(updatedList?.pages[0]?.items[1]?.ban_reason).toBe('malware');
  });

  it('invalidates webhooks and audit caches on webhook.auto_disabled and resyncs on resync frame', async () => {
    const queryClient = new QueryClient();
    const invalidateSpy = vi.spyOn(queryClient, 'invalidateQueries');
    const warnToastSpy = vi.spyOn(toast, 'warning').mockImplementation(() => '');

    const autoDisabledEvt = {
      id: '101-xyz',
      type: 'webhook.auto_disabled',
      resource_type: 'webhook',
      resource_id: '12',
      summary: 'Webhook #12 连续失败达到 10 次已自动停用',
      occurred_at: '2026-11-28T12:01:00Z',
      data: { webhook_id: 12, delivery_id: 'dlv_9', threshold: 10 },
    };

    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      streamFromEvents([
        'event: resync\ndata: {"reason":"reconnect"}\n\n',
        `id: 101-xyz\nevent: webhook.auto_disabled\ndata: ${JSON.stringify(autoDisabledEvt)}\n\n`,
      ]),
    );

    renderHook(() => useOrgEvents(9, true), {
      wrapper: ({ children }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      ),
    });

    await waitFor(() => {
      expect(warnToastSpy).toHaveBeenCalledWith('Webhook #12 连续失败达到 10 次已自动停用');
    });
    await waitFor(() => {
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: linkKeys.all(9) });
    });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: webhookKeys.list(9) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: auditKeys.all(9) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: overviewKeys.all(9) });
  });

  it('invalidates import and workspace caches cleanly for bulk import SSE events', async () => {
    const queryClient = new QueryClient();
    const invalidateSpy = vi.spyOn(queryClient, 'invalidateQueries');
    const warnToastSpy = vi.spyOn(toast, 'warning').mockImplementation(() => '');
    const errToastSpy = vi.spyOn(toast, 'error').mockImplementation(() => '');

    const progressEvt = {
      id: '200-p',
      type: 'link.bulk_import.progress',
      resource_type: 'import_job',
      resource_id: '55',
      summary: '批量导入 batch.csv 处理中：200/500',
      occurred_at: '2026-11-29T10:00:00Z',
      data: { import_job_id: 55, processed_rows: 200, total_rows: 500 },
    };
    const completedEvt = {
      id: '201-c',
      type: 'link.bulk_import.completed',
      resource_type: 'import_job',
      resource_id: '55',
      summary: '批量导入 batch.csv 已完成：成功 490 条，失败 10 条',
      occurred_at: '2026-11-29T10:01:00Z',
      data: { import_job_id: 55, succeeded_rows: 490, failed_rows: 10 },
    };
    const failedEvt = {
      id: '202-f',
      type: 'link.bulk_import.failed',
      resource_type: 'import_job',
      resource_id: '56',
      summary: '批量导入 bad.csv 失败',
      occurred_at: '2026-11-29T10:02:00Z',
      data: { import_job_id: 56 },
    };

    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      streamFromEvents([
        `id: 200-p\nevent: link.bulk_import.progress\ndata: ${JSON.stringify(progressEvt)}\n\n`,
        `id: 201-c\nevent: link.bulk_import.completed\ndata: ${JSON.stringify(completedEvt)}\n\n`,
        `id: 202-f\nevent: link.bulk_import.failed\ndata: ${JSON.stringify(failedEvt)}\n\n`,
      ]),
    );

    renderHook(() => useOrgEvents(6, true), {
      wrapper: ({ children }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      ),
    });

    await waitFor(() => {
      expect(warnToastSpy).toHaveBeenCalledWith(completedEvt.summary);
      expect(errToastSpy).toHaveBeenCalledWith(failedEvt.summary);
    });
    await waitFor(() => {
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: linkImportKeys.all(6) });
    });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: linkKeys.all(6) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: auditKeys.all(6) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: overviewKeys.all(6) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: authKeys.me });
  });

  it('deduplicates replayed event IDs and coalesces resync invalidation bursts', async () => {
    const queryClient = new QueryClient();
    const invalidateSpy = vi.spyOn(queryClient, 'invalidateQueries');
    const errToastSpy = vi.spyOn(toast, 'error').mockImplementation(() => '');

    const failedEvt = {
      id: 'dup-301',
      type: 'link.bulk_import.failed',
      resource_type: 'import_job',
      resource_id: '77',
      summary: '批量导入 dup.csv 失败',
      occurred_at: '2026-11-30T10:00:00Z',
      data: { import_job_id: 77 },
    };

    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      streamFromEvents([
        'event: resync\ndata: {"reason":"reconnect"}\n\n',
        'event: resync\ndata: {"reason":"lag"}\n\n',
        `id: dup-301\nevent: link.bulk_import.failed\ndata: ${JSON.stringify(failedEvt)}\n\n`,
        `id: dup-301\nevent: link.bulk_import.failed\ndata: ${JSON.stringify(failedEvt)}\n\n`,
      ]),
    );

    renderHook(() => useOrgEvents(11, true), {
      wrapper: ({ children }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      ),
    });

    await waitFor(() => {
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: linkKeys.all(11) });
    });
    expect(errToastSpy).toHaveBeenCalledTimes(1);
    const linkAllCalls = invalidateSpy.mock.calls.filter(
      ([arg]) => JSON.stringify(arg?.queryKey) === JSON.stringify(linkKeys.all(11)),
    );
    expect(linkAllCalls).toHaveLength(1);
  });

  it('invalidates domain list and audit logs on domain.verified and domain.verify_failed events', async () => {
    const queryClient = new QueryClient();
    const invalidateSpy = vi.spyOn(queryClient, 'invalidateQueries');
    const successToastSpy = vi.spyOn(toast, 'success').mockImplementation(() => '');
    const errToastSpy = vi.spyOn(toast, 'error').mockImplementation(() => '');

    const okEvt = {
      id: 'dom-401',
      type: 'domain.verified',
      resource_type: 'domain',
      resource_id: '11',
      summary: 'domain verified: go.acme.com',
      occurred_at: '2026-12-03T10:00:00Z',
    };
    const failEvt = {
      id: 'dom-402',
      type: 'domain.verify_failed',
      resource_type: 'domain',
      resource_id: '12',
      summary: 'domain verification failed: bad.acme.com',
      occurred_at: '2026-12-03T10:01:00Z',
    };

    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      streamFromEvents([
        `id: dom-401\nevent: domain.verified\ndata: ${JSON.stringify(okEvt)}\n\n`,
        `id: dom-402\nevent: domain.verify_failed\ndata: ${JSON.stringify(failEvt)}\n\n`,
      ]),
    );

    renderHook(() => useOrgEvents(15, true), {
      wrapper: ({ children }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      ),
    });

    await waitFor(() => {
      expect(successToastSpy).toHaveBeenCalledWith(okEvt.summary);
      expect(errToastSpy).toHaveBeenCalledWith(failEvt.summary);
    });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: domainKeys.list(15) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: auditKeys.all(15) });
  });
});
