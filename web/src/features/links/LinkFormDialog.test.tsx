import { useState } from 'react';
import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ENDPOINTS } from '@/lib/endpoints';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import { LinkFormDialog } from './LinkFormDialog';

function renderLinkDialog() {
  function Harness() {
    const [open, setOpen] = useState(true);
    return <LinkFormDialog orgId={1} open={open} onOpenChange={setOpen} />;
  }
  return renderWithOrg(<Harness />, { orgId: 1, role: 'owner' });
}

describe('LinkFormDialog (Zod + RHF + server field + dirty confirm + Idempotency-Key)', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('validates invalid URL locally, binds server field errors inline, and reuses Idempotency-Key on retry', async () => {
    const user = userEvent.setup();
    const postKeys: string[] = [];
    let linkAttempt = 0;

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [],
          features: { analytics: true, webhooks: false, risk_scan: false, email: false },
        });
      }
      if (url === ENDPOINTS.tags.listCreate) {
        return jsonResponse({ items: [] });
      }
      if (url === ENDPOINTS.links.listCreate && init?.method === 'POST') {
        const headers = (init.headers ?? {}) as Record<string, string>;
        postKeys.push(headers['Idempotency-Key'] ?? '');
        linkAttempt += 1;
        if (linkAttempt === 1) {
          return jsonResponse({ code: 'INTERNAL_ERROR', message: 'internal error' }, 500);
        }
        if (linkAttempt === 2) {
          return jsonResponse(
            { code: 'INVALID_TITLE', message: 'link: invalid title', details: { field: 'title' } },
            400,
          );
        }
        return jsonResponse(
          {
            code: 'AbCd1234',
            url: 'https://example.com/ok',
            title: '好标题',
            version: 1,
            status: 'active',
            created_at: '2026-11-28T10:00:00Z',
          },
          201,
        );
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderLinkDialog();

    const urlInput = await screen.findByLabelText('目标网址');
    await user.type(urlInput, 'ftp://bad.example');
    await user.click(screen.getByRole('button', { name: '生成短链' }));

    expect(await screen.findByText('请输入有效的 http 或 https 目标地址')).toBeInTheDocument();
    expect(
      fetchSpy.mock.calls.some(
        ([u, i]) => String(u) === ENDPOINTS.links.listCreate && i?.method === 'POST',
      ),
    ).toBe(false);

    await user.clear(urlInput);
    await user.type(urlInput, 'https://example.com/ok');
    const titleInput = screen.getByLabelText('标题 / 备注（可选）');
    await user.type(titleInput, '坏标题');

    // 第 1 次 500 后不变草稿重试 -> 复用相同 Idempotency-Key；第 2 次服务端返回 title 字段级错误。
    await user.click(screen.getByRole('button', { name: '生成短链' }));
    expect(await screen.findByText('服务暂时不可用，请稍后重试')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '生成短链' }));
    await waitFor(() => {
      expect(titleInput).toHaveAttribute('aria-invalid', 'true');
    });
    expect(await screen.findByRole('alert')).toHaveTextContent('标题格式无效');
    expect(postKeys[0]).toBeTruthy();
    expect(postKeys[1]).toBe(postKeys[0]);

    // 修改 title 后重试 -> 自动轮换新 Idempotency-Key 并成功生成。
    await user.clear(titleInput);
    await user.type(titleInput, '好标题');
    await user.click(screen.getByRole('button', { name: '生成短链' }));
    expect(await screen.findByText('短链已生成')).toBeInTheDocument();
    expect(postKeys[2]).toBeTruthy();
    expect(postKeys[2]).not.toBe(postKeys[0]);
  });

  it('guards dirty close with ConfirmDialog', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [],
          features: { analytics: false, webhooks: false, risk_scan: false, email: false },
        });
      }
      if (url === ENDPOINTS.tags.listCreate) {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderLinkDialog();
    await user.type(await screen.findByLabelText('目标网址'), 'https://example.com/draft');
    await user.click(screen.getByRole('button', { name: '取消' }));

    expect(await screen.findByText('放弃未保存的更改？')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '确认放弃' }));
    await waitFor(() => {
      expect(screen.queryByLabelText('目标网址')).not.toBeInTheDocument();
    });
  });

  it('omits unchanged url from PATCH payload and blocks no-op edits locally', async () => {
    const user = userEvent.setup();
    const patchBodies: unknown[] = [];

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [],
          features: { analytics: false, webhooks: false, risk_scan: false, email: false },
        });
      }
      if (url === ENDPOINTS.tags.listCreate) {
        return jsonResponse({ items: [] });
      }
      if (url === ENDPOINTS.links.detail('EdIt1234', 0) && init?.method === 'PATCH') {
        const body = JSON.parse(String(init.body ?? '{}')) as unknown;
        patchBodies.push(body);
        return jsonResponse({
          code: 'EdIt1234',
          url: 'https://example.com/same',
          title: '更新标题',
          version: 4,
          status: 'active',
          created_at: '2026-11-28T10:00:00Z',
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const editingLink = {
      code: 'EdIt1234',
      url: 'https://example.com/same',
      title: '原标题',
      version: 3,
      status: 'active' as const,
      created_at: '2026-11-28T10:00:00Z',
      clicks: 0,
      clicks_today: 0,
    };

    renderWithOrg(
      <LinkFormDialog orgId={1} open onOpenChange={() => {}} editingLink={editingLink} />,
      { orgId: 1, role: 'owner' },
    );

    // 未改动任何字段时拦截在本地，不发 PATCH。
    await user.click(await screen.findByRole('button', { name: '保存修改' }));
    expect(await screen.findByText('当前表单内容未发生变更，无需保存')).toBeInTheDocument();
    expect(fetchSpy.mock.calls.some(([, i]) => i?.method === 'PATCH')).toBe(false);

    // 仅修改 title 时，PATCH 请求体只带 title（+ expected_version），绝不冗余带上未改的 url。
    const titleInput = screen.getByLabelText('标题 / 备注（可选）');
    await user.clear(titleInput);
    await user.type(titleInput, '更新标题');
    await user.click(screen.getByRole('button', { name: '保存修改' }));

    await waitFor(() => {
      expect(patchBodies).toHaveLength(1);
    });
    expect(patchBodies[0]).toEqual({ title: '更新标题', expected_version: 3 });
  });

  it('auto-fetches title after debounce, aborts stale requests, respects manual edits, and supports manual re-fetch', async () => {
    const user = userEvent.setup();
    const signals: AbortSignal[] = [];
    let resolveFirst!: (res: Response) => void;
    let fetchCount = 0;

    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return Promise.resolve(
          jsonResponse({
            auth_methods: [],
            features: { analytics: true, webhooks: false, risk_scan: false, email: false },
          }),
        );
      }
      if (url === ENDPOINTS.tags.listCreate) {
        return Promise.resolve(jsonResponse({ items: [] }));
      }
      if (url === ENDPOINTS.links.fetchTitle && init?.method === 'POST') {
        fetchCount += 1;
        if (init.signal) signals.push(init.signal);
        if (fetchCount === 1) {
          return new Promise<Response>((resolve) => {
            resolveFirst = resolve;
          });
        }
        return Promise.resolve(jsonResponse({ title: '第二页标题' }));
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderLinkDialog();
    const urlInput = await screen.findByLabelText('目标网址');
    const titleInput = screen.getByLabelText('标题 / 备注（可选）');

    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      fireEvent.change(urlInput, { target: { value: 'https://example.com/first' } });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(520);
      });
      expect(fetchCount).toBe(1);
      expect(signals[0]?.aborted).toBe(false);

      // URL 变更时应立即 abort 上一次仍在途中的请求。
      fireEvent.change(urlInput, { target: { value: 'https://example.com/second' } });
      expect(signals[0]?.aborted).toBe(true);
      resolveFirst(jsonResponse({ title: '过期第一页标题' }));

      await act(async () => {
        await vi.advanceTimersByTimeAsync(520);
      });
      await waitFor(() => {
        expect(titleInput).toHaveValue('第二页标题');
      });

      // 用户手动编辑标题后，再次修改 URL 不得覆盖手动内容。
      fireEvent.change(titleInput, { target: { value: '手工标题' } });
      fireEvent.change(urlInput, { target: { value: 'https://example.com/third' } });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(520);
      });
      expect(fetchCount).toBe(2);
      expect(titleInput).toHaveValue('手工标题');
    } finally {
      vi.useRealTimers();
    }

    // 显式点击「获取标题」按钮允许重新抓取并填充。
    await user.click(screen.getByRole('button', { name: '自动获取网页标题' }));
    await waitFor(() => {
      expect(fetchCount).toBe(3);
      expect(titleInput).toHaveValue('第二页标题');
    });
  });

  it('supports verified custom domain selection and custom slug validation on create', async () => {
    const user = userEvent.setup();
    const postBodies: Array<Record<string, unknown>> = [];

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [],
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: false,
            email: false,
            domains: true,
          },
        });
      }
      if (url === ENDPOINTS.tags.listCreate) {
        return jsonResponse({ items: [] });
      }
      if (url === ENDPOINTS.domains.listCreate) {
        return jsonResponse({
          items: [
            {
              id: 8,
              host: 'go.acme.com',
              status: 'verified',
              txt_record_host: '_ori-verify.go.acme.com',
              verification_token: 'tok-8',
              active_link_count: 0,
              created_at: '2026-12-03T08:00:00Z',
              updated_at: '2026-12-03T08:00:00Z',
            },
            {
              id: 9,
              host: 'pending.acme.com',
              status: 'pending',
              txt_record_host: '_ori-verify.pending.acme.com',
              verification_token: 'tok-9',
              active_link_count: 0,
              created_at: '2026-12-03T08:00:00Z',
              updated_at: '2026-12-03T08:00:00Z',
            },
          ],
        });
      }
      if (url === ENDPOINTS.links.listCreate && init?.method === 'POST') {
        const body = JSON.parse(String(init.body)) as Record<string, unknown>;
        postBodies.push(body);
        return jsonResponse(
          {
            code: 'launch',
            domain_id: 8,
            domain_host: 'go.acme.com',
            short_path: '/launch',
            url: 'https://example.com/product',
            version: 1,
            status: 'active',
            created_at: '2026-12-03T10:00:00Z',
          },
          201,
        );
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderLinkDialog();

    const urlInput = await screen.findByLabelText('目标网址');
    await user.type(urlInput, 'https://example.com/product');

    // Only verified custom domain is selectable
    await user.click(await screen.findByRole('combobox', { name: '短链域名' }));
    expect(screen.queryByRole('option', { name: 'pending.acme.com' })).not.toBeInTheDocument();
    await user.click(await screen.findByRole('option', { name: 'go.acme.com' }));

    // Invalid custom slug rejected locally
    const slugInput = screen.getByLabelText('自定义短码（可选）');
    await user.type(slugInput, 'api');
    await user.click(screen.getByRole('button', { name: '生成短链' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('不能使用保留词');

    await user.clear(slugInput);
    await user.type(slugInput, 'launch');
    await user.click(screen.getByRole('button', { name: '生成短链' }));

    expect(await screen.findByText('短链已生成')).toBeInTheDocument();
    expect(screen.getByTestId('created-short-url')).toHaveTextContent('https://go.acme.com/launch');
    expect(postBodies).toEqual([
      {
        url: 'https://example.com/product',
        code: 'launch',
        domain_id: 8,
      },
    ]);
  });

  it('sends ?domain_id=0 on submit, pull-latest, and overwrite-with-mine for default-domain links', async () => {
    const user = userEvent.setup();
    const requestedUrls: Array<{ method: string; url: string }> = [];
    let attempt = 0;

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [],
          features: {
            analytics: false,
            webhooks: false,
            risk_scan: false,
            email: false,
            domains: true,
          },
        });
      }
      if (url === ENDPOINTS.tags.listCreate) {
        return jsonResponse({ items: [] });
      }
      if (url.startsWith('/api/v1/links/promo')) {
        requestedUrls.push({ method, url });
        if (url === ENDPOINTS.links.detail('promo')) {
          return jsonResponse(
            { code: 'LINK_CODE_AMBIGUOUS', message: 'ambiguous code across domains' },
            409,
          );
        }
        if (url === ENDPOINTS.links.detail('promo', 0) && method === 'PATCH') {
          attempt += 1;
          if (attempt === 1) {
            return jsonResponse(
              { code: 'LINK_VERSION_CONFLICT', message: 'link version conflict' },
              409,
            );
          }
          return jsonResponse({
            code: 'promo',
            url: 'https://example.com/mine',
            title: '我的标题',
            version: 3,
            status: 'active',
            created_at: '2026-12-03T10:00:00Z',
          });
        }
        if (url === ENDPOINTS.links.detail('promo', 0) && method === 'GET') {
          return jsonResponse({
            code: 'promo',
            url: 'https://example.com/latest',
            title: '队友更新',
            version: 2,
            status: 'active',
            created_at: '2026-12-03T10:00:00Z',
          });
        }
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });

    const editingLink = {
      code: 'promo',
      url: 'https://example.com/original',
      title: '原标题',
      version: 1,
      status: 'active' as const,
      created_at: '2026-12-03T09:00:00Z',
    };

    const onOpenChange = vi.fn();
    renderWithOrg(
      <LinkFormDialog orgId={1} open onOpenChange={onOpenChange} editingLink={editingLink} />,
      { orgId: 1, role: 'owner' },
    );

    const titleInput = await screen.findByLabelText('标题 / 备注（可选）');
    await user.clear(titleInput);
    await user.type(titleInput, '我的标题');
    await user.click(screen.getByRole('button', { name: '保存修改' }));

    expect(await screen.findByText('检测到并发修改冲突（版本已过期）')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '拉取最新内容' }));
    await waitFor(() => {
      expect(screen.getByLabelText('目标网址')).toHaveValue('https://example.com/latest');
    });

    await user.click(screen.getByRole('button', { name: '用我的修改覆盖' }));
    await waitFor(() => {
      expect(onOpenChange).toHaveBeenCalledWith(false);
    });

    expect(requestedUrls).toEqual([
      { method: 'PATCH', url: '/api/v1/links/promo?domain_id=0' },
      { method: 'GET', url: '/api/v1/links/promo?domain_id=0' },
      { method: 'PATCH', url: '/api/v1/links/promo?domain_id=0' },
    ]);
  });
});
