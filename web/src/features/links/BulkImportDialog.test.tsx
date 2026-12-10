import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { auditKeys } from '@/features/audit/api';
import { authKeys } from '@/features/auth/api';
import { domainKeys } from '@/features/domains/api';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import { linkKeys, tagKeys } from './api';
import { BulkImportDialog } from './BulkImportDialog';

describe('BulkImportDialog', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('previews CSV, uploads with text/csv + Idempotency-Key, displays history errors, and downloads errors CSV', async () => {
    const user = userEvent.setup();
    let jobsList = [
      {
        id: 11,
        filename: 'past-job.csv',
        status: 'completed',
        total_rows: 3,
        processed_rows: 3,
        succeeded_rows: 2,
        failed_rows: 1,
        last_processed_row: 3,
        actor_kind: 'user',
        created_at: '2026-11-29T09:00:00Z',
        updated_at: '2026-11-29T09:00:05Z',
      },
    ];

    Object.defineProperty(URL, 'createObjectURL', {
      value: vi.fn(() => 'blob:errors-csv'),
      writable: true,
      configurable: true,
    });
    Object.defineProperty(URL, 'revokeObjectURL', {
      value: vi.fn(),
      writable: true,
      configurable: true,
    });
    const clickSpy = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(() => undefined);

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const parsed = new URL(String(input), 'http://localhost');
      if (parsed.pathname === '/api/v1/link-imports' && init?.method === 'POST') {
        const created = {
          id: 12,
          filename: parsed.searchParams.get('filename') ?? 'import.csv',
          status: 'pending',
          total_rows: 2,
          processed_rows: 0,
          succeeded_rows: 0,
          failed_rows: 0,
          last_processed_row: 0,
          actor_kind: 'user',
          created_at: '2026-11-29T10:00:00Z',
          updated_at: '2026-11-29T10:00:00Z',
        };
        jobsList = [created, ...jobsList];
        return jsonResponse(created, 202);
      }
      if (parsed.pathname === '/api/v1/link-imports') {
        return jsonResponse({ items: jobsList });
      }
      if (parsed.pathname === '/api/v1/link-imports/11/errors') {
        return jsonResponse({
          items: [
            {
              row_number: 2,
              raw_url: 'ftp://bad.example',
              error_code: 'INVALID_URL',
              error_message: 'url: only http and https are allowed',
              created_at: '2026-11-29T09:00:03Z',
            },
          ],
        });
      }
      if (parsed.pathname === '/api/v1/link-imports/11/errors.csv') {
        return new Response('row_number,url,error_code\n2,ftp://bad.example,INVALID_URL\n', {
          status: 200,
          headers: {
            'Content-Type': 'text/csv; charset=utf-8',
            'Content-Disposition': 'attachment; filename="import-11-errors.csv"',
          },
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(<BulkImportDialog orgId={5} open onOpenChange={() => undefined} />, {
      orgId: 5,
      role: 'member',
    });

    expect(await screen.findByText('past-job.csv')).toBeInTheDocument();

    const csvFile = new File(
      ['url,title\nhttps://example.com/ok,Valid\nftp://bad,Bad\n'],
      'campaign.csv',
      { type: 'text/csv' },
    );
    const fileInput = screen.getByLabelText('选择 CSV 文件');
    await user.upload(fileInput, csvFile);

    expect(await screen.findByText(/预计可通过 1 条，预检异常 1 条/)).toBeInTheDocument();
    expect(screen.getByText('就绪')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '确认开始导入' }));

    await waitFor(() => {
      const postCall = fetchSpy.mock.calls.find(
        ([input, init]) =>
          String(input).startsWith('/api/v1/link-imports') && init?.method === 'POST',
      );
      expect(postCall).toBeDefined();
      const headers = postCall?.[1]?.headers as Record<string, string>;
      expect(headers['Content-Type']).toBe('text/csv; charset=utf-8');
      expect(headers['Idempotency-Key']).toBeTruthy();
    });

    expect(await screen.findByText('campaign.csv')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '查看失败明细' }));
    expect(await screen.findByText(/第 2 行 · ftp:\/\/bad\.example/)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '下载失败明细 CSV' }));
    await waitFor(() => {
      expect(clickSpy).toHaveBeenCalledTimes(1);
    });
  });

  it('warns in preview when CSV references a tag not created in the organization', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const parsed = new URL(String(input), 'http://localhost');
      if (parsed.pathname === '/api/v1/link-imports') {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(
      <BulkImportDialog
        orgId={5}
        open
        onOpenChange={() => undefined}
        knownTags={[{ name: 'prod' }]}
      />,
      { orgId: 5, role: 'member' },
    );

    const csvFile = new File(
      ['url,title,tags\nhttps://example.com/ok,Valid,PROD\nhttps://example.com/bad,Bad,missing\n'],
      'tags.csv',
      { type: 'text/csv' },
    );
    await user.upload(screen.getByLabelText('选择 CSV 文件'), csvFile);

    expect(await screen.findByText(/预计可通过 1 条，预检异常 1 条/)).toBeInTheDocument();
    expect(screen.getByText(/标签「missing」尚未创建/)).toBeInTheDocument();
  });

  it('renders error alert when history fails and blocks closing while upload is pending', async () => {
    const user = userEvent.setup();
    const onOpenChange = vi.fn();
    const pending: { resolve: ((res: Response) => void) | null } = { resolve: null };
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const parsed = new URL(String(input), 'http://localhost');
      if (parsed.pathname === '/api/v1/link-imports' && init?.method === 'POST') {
        return new Promise<Response>((resolve) => {
          pending.resolve = resolve;
        });
      }
      if (parsed.pathname === '/api/v1/link-imports') {
        return jsonResponse({ code: 'INTERNAL_ERROR', message: 'history unavailable' }, 500);
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(<BulkImportDialog orgId={5} open onOpenChange={onOpenChange} />, {
      orgId: 5,
      role: 'member',
    });

    expect(await screen.findByText(/服务暂时不可用/)).toBeInTheDocument();

    const csvFile = new File(['url\nhttps://example.com/ok\n'], 'lock.csv', { type: 'text/csv' });
    await user.upload(screen.getByLabelText('选择 CSV 文件'), csvFile);
    await user.click(await screen.findByRole('button', { name: '确认开始导入' }));

    await waitFor(() => {
      expect(pending.resolve).not.toBeNull();
    });
    await user.click(screen.getByRole('button', { name: '关闭' }));
    expect(onOpenChange).not.toHaveBeenCalled();

    pending.resolve?.(
      jsonResponse({
        id: 22,
        filename: 'lock.csv',
        status: 'pending',
        total_rows: 1,
        processed_rows: 0,
        succeeded_rows: 0,
        failed_rows: 0,
        created_at: '2026-11-30T10:00:00Z',
        updated_at: '2026-11-30T10:00:00Z',
      }),
    );
    await waitFor(() => {
      expect(screen.queryByText(/预计可通过/)).not.toBeInTheDocument();
    });
    await user.click(screen.getByRole('button', { name: '关闭' }));
    expect(onOpenChange).toHaveBeenCalledWith(false);
  });

  it('invalidates links, tags, audit, domains, and /me caches when polling sees a running job complete or fail without SSE', async () => {
    const user = userEvent.setup();
    let job31Status: 'running' | 'completed' = 'running';
    let job32Status: 'pending' | 'failed' = 'pending';

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const parsed = new URL(String(input), 'http://localhost');
      if (parsed.pathname === '/api/v1/link-imports') {
        return jsonResponse({
          items: [
            {
              id: 31,
              filename: 'poll-job.csv',
              status: job31Status,
              total_rows: 10,
              processed_rows: job31Status === 'running' ? 4 : 10,
              succeeded_rows: job31Status === 'completed' ? 10 : 0,
              failed_rows: 0,
              last_processed_row: job31Status === 'running' ? 4 : 10,
              actor_kind: 'user',
              created_at: '2026-12-07T09:00:00Z',
              updated_at: '2026-12-07T09:00:05Z',
            },
            {
              id: 32,
              filename: 'fail-job.csv',
              status: job32Status,
              total_rows: 5,
              processed_rows: job32Status === 'pending' ? 0 : 2,
              succeeded_rows: 0,
              failed_rows: job32Status === 'failed' ? 2 : 0,
              last_processed_row: job32Status === 'pending' ? 0 : 2,
              error_message: job32Status === 'failed' ? 'worker aborted' : undefined,
              actor_kind: 'user',
              created_at: '2026-12-07T09:01:00Z',
              updated_at: '2026-12-07T09:01:05Z',
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    const { queryClient } = renderWithOrg(
      <BulkImportDialog orgId={5} open onOpenChange={() => undefined} />,
      { orgId: 5, role: 'member' },
    );
    const invalidateSpy = vi.spyOn(queryClient, 'invalidateQueries');

    expect(await screen.findByText('poll-job.csv')).toBeInTheDocument();
    expect(screen.getByText('处理中')).toBeInTheDocument();
    expect(screen.getByText('排队中')).toBeInTheDocument();
    expect(invalidateSpy).not.toHaveBeenCalled();

    // 任务 31 从 running 转为 completed -> 必须失效 5 组关联缓存。
    job31Status = 'completed';
    await user.click(screen.getByRole('button', { name: '刷新' }));

    await waitFor(() => {
      expect(screen.getByText('已完成')).toBeInTheDocument();
    });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: linkKeys.all(5) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: tagKeys.all(5) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: auditKeys.all(5) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: domainKeys.all(5) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: authKeys.me });

    // 任务 32 从 pending 转为 failed -> 同样必须失效 5 组关联缓存。
    invalidateSpy.mockClear();
    job32Status = 'failed';
    await user.click(screen.getByRole('button', { name: '刷新' }));

    await waitFor(() => {
      expect(screen.getByText('失败')).toBeInTheDocument();
    });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: linkKeys.all(5) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: tagKeys.all(5) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: auditKeys.all(5) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: domainKeys.all(5) });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: authKeys.me });

    // 所有任务均已终态后再次刷新不应重复失效关联缓存。
    invalidateSpy.mockClear();
    await user.click(screen.getByRole('button', { name: '刷新' }));
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '刷新' })).toBeEnabled();
    });
    expect(invalidateSpy).not.toHaveBeenCalled();
  });

  it('preserves APIError on upload failure so 5xx shows X-Request-ID and 429 shows countdown', async () => {
    const user = userEvent.setup();
    let failMode: '500' | '429' = '500';

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const parsed = new URL(String(input), 'http://localhost');
      if (parsed.pathname === '/api/v1/link-imports' && init?.method === 'POST') {
        if (failMode === '500') {
          return new Response(JSON.stringify({ code: 'INTERNAL_ERROR', message: 'boom' }), {
            status: 500,
            headers: {
              'Content-Type': 'application/json',
              'X-Request-ID': 'req-import-500',
            },
          });
        }
        return new Response(
          JSON.stringify({ code: 'RATE_LIMIT_EXCEEDED', message: 'too many requests' }),
          {
            status: 429,
            headers: {
              'Content-Type': 'application/json',
              'Retry-After': '25',
            },
          },
        );
      }
      if (parsed.pathname === '/api/v1/link-imports') {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(<BulkImportDialog orgId={5} open onOpenChange={() => undefined} />, {
      orgId: 5,
      role: 'member',
    });

    const csvFile = new File(['url\nhttps://example.com/ok\n'], 'err.csv', { type: 'text/csv' });
    await user.upload(screen.getByLabelText('选择 CSV 文件'), csvFile);
    await user.click(await screen.findByRole('button', { name: '确认开始导入' }));

    expect(await screen.findByText('请求编号：req-import-500')).toBeInTheDocument();

    failMode = '429';
    await user.click(screen.getByRole('button', { name: '确认开始导入' }));
    expect(await screen.findByText(/请等待 \d+ 秒后再重试/)).toBeInTheDocument();
  });

  it('disables submit when all preview rows are invalid and clears draft on cancel', async () => {
    const user = userEvent.setup();
    const onOpenChange = vi.fn();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (new URL(String(input), 'http://localhost').pathname === '/api/v1/link-imports') {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(<BulkImportDialog orgId={5} open onOpenChange={onOpenChange} />, {
      orgId: 5,
      role: 'member',
    });

    const invalidFile = new File(['url\nftp://bad-1\nftp://bad-2\n'], 'all-bad.csv', {
      type: 'text/csv',
    });
    await user.upload(screen.getByLabelText('选择 CSV 文件'), invalidFile);

    expect(
      await screen.findByText('当前 CSV 中没有可通过预检的有效记录，请修正文件后重新上传。'),
    ).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '确认开始导入' })).toBeDisabled();

    await user.click(screen.getByRole('button', { name: '取消' }));
    expect(onOpenChange).toHaveBeenCalledWith(false);
    expect(screen.queryByText('all-bad.csv')).not.toBeInTheDocument();
  });

  it('translates failed import job error_message into Chinese without exposing raw English', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (new URL(String(input), 'http://localhost').pathname === '/api/v1/link-imports') {
        return jsonResponse({
          items: [
            {
              id: 41,
              filename: 'timeout-job.csv',
              status: 'failed',
              total_rows: 100,
              processed_rows: 20,
              succeeded_rows: 20,
              failed_rows: 0,
              last_processed_row: 20,
              error_message: 'import job timed out',
              actor_kind: 'user',
              created_at: '2026-12-08T09:00:00Z',
              updated_at: '2026-12-08T10:00:00Z',
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(<BulkImportDialog orgId={5} open onOpenChange={() => undefined} />, {
      orgId: 5,
      role: 'member',
    });

    expect(
      await screen.findByText('任务异常：批量导入任务执行超时，请拆分文件或稍后重试'),
    ).toBeInTheDocument();
    expect(screen.queryByText(/import job timed out/i)).not.toBeInTheDocument();
  });
});
