import { screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ENDPOINTS } from '@/lib/endpoints';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import { TagManagerDialog } from './TagManagerDialog';

describe('TagManagerDialog', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('shows loading skeleton while pending and suppresses empty-state copy on error without cached data', async () => {
    let resolveTags!: (res: Response) => void;
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      if (String(input) === ENDPOINTS.tags.listCreate) {
        return new Promise<Response>((resolve) => {
          resolveTags = resolve;
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(<TagManagerDialog orgId={1} open onOpenChange={() => undefined} writable />, {
      orgId: 1,
      role: 'owner',
    });

    expect(await screen.findByLabelText('正在加载标签列表')).toBeInTheDocument();
    expect(screen.queryByText(/当前组织还没有标签/)).not.toBeInTheDocument();

    resolveTags(
      new Response(JSON.stringify({ code: 'INTERNAL_ERROR', message: 'db down' }), {
        status: 500,
        headers: {
          'Content-Type': 'application/json',
          'X-Request-ID': 'req-tags-500',
        },
      }),
    );

    expect(await screen.findByText(/加载标签失败/)).toBeInTheDocument();
    expect(screen.getByText('请求编号：req-tags-500')).toBeInTheDocument();
    expect(screen.queryByLabelText('正在加载标签列表')).not.toBeInTheDocument();
    expect(screen.queryByText(/当前组织还没有标签/)).not.toBeInTheDocument();
  });

  it('shows empty-state copy only after tags successfully load empty', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (String(input) === ENDPOINTS.tags.listCreate) {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(<TagManagerDialog orgId={1} open onOpenChange={() => undefined} writable />, {
      orgId: 1,
      role: 'owner',
    });

    expect(await screen.findByText(/当前组织还没有标签/)).toBeInTheDocument();
    expect(screen.queryByLabelText('正在加载标签列表')).not.toBeInTheDocument();
  });
});
