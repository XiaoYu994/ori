import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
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
    await user.click(screen.getByRole('button', { name: '确认开始导入' }));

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
});
