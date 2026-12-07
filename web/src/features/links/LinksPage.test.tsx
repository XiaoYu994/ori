import { act, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { NavLink, Route, Routes, useLocation } from 'react-router';
import { toast } from 'sonner';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { routes } from '@/app/routes';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import { LinksPage } from './LinksPage';

function capabilitiesPayload(overrides?: { analytics?: boolean; public_base_url?: string }) {
  return {
    auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
    features: {
      analytics: overrides?.analytics ?? true,
      webhooks: true,
      risk_scan: true,
      email: false,
    },
    ...(overrides?.public_base_url ? { public_base_url: overrides.public_base_url } : {}),
  };
}

describe('LinksPage', () => {
  afterEach(() => {
    localStorage.clear();
    vi.restoreAllMocks();
  });

  it('uses public_base_url, localizes ban reason, and locks mutations on banned links', async () => {
    const user = userEvent.setup();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload({ public_base_url: 'https://s.example.com' }));
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({
          items: [
            {
              code: 'Actv1234',
              url: 'https://example.com/ok',
              status: 'active',
              created_at: '2026-11-23T08:00:00Z',
              clicks: 42,
              clicks_today: 5,
            },
            {
              code: 'Bann9999',
              url: 'https://phish.example/bad',
              status: 'banned',
              ban_reason: 'phishing',
              created_at: '2026-11-23T07:00:00Z',
              clicks: 1,
              clicks_today: 0,
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, { orgId: 9, role: 'owner', linkUsage: 12, linkQuota: 1000 });

    const shortAnchor = await screen.findByRole('link', { name: /s\.example\.com\/r\/Actv1234/ });
    expect(shortAnchor).toHaveAttribute('href', 'https://s.example.com/r/Actv1234');
    expect(screen.getByText(/已封禁 · 钓鱼风险/)).toBeInTheDocument();

    expect(fetchSpy).toHaveBeenCalledWith(
      '/api/v1/links?limit=20&sort=id',
      expect.objectContaining({
        credentials: 'same-origin',
        headers: expect.objectContaining({ 'X-Org-ID': '9' }),
      }),
    );

    await user.click(screen.getByRole('button', { name: '操作 Bann9999' }));
    expect(await screen.findByText('封禁链接不可修改或删除')).toBeInTheDocument();
    expect(screen.getByRole('menuitem', { name: /编辑目标网址/ })).toHaveAttribute('data-disabled');
    expect(screen.getByRole('menuitem', { name: /移入回收站/ })).toHaveAttribute('data-disabled');
  });

  it('shows read-only banner and hides write controls and quick-shorten bar for viewer role', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      return jsonResponse({
        items: [
          {
            code: 'View1234',
            url: 'https://example.com/read-only',
            status: 'active',
            created_at: '2026-11-23T08:00:00Z',
            clicks: 3,
            clicks_today: 1,
          },
        ],
      });
    });

    renderWithOrg(<LinksPage />, { orgId: 1, role: 'viewer' });

    expect(await screen.findByText('/r/View1234')).toBeInTheDocument();
    expect(screen.getByText(/只读成员权限/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /创建短链/ })).not.toBeInTheDocument();
    expect(screen.queryByLabelText('极速缩短长链接')).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '操作 View1234' }));
    expect(await screen.findByRole('menuitem', { name: /查看二维码/ })).toBeInTheDocument();
    expect(screen.queryByRole('menuitem', { name: /编辑目标网址/ })).not.toBeInTheDocument();
  });

  it('creates a link via shortcut C and via Quick Shorten Bar', async () => {
    const user = userEvent.setup();
    let count = 0;
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload({ public_base_url: 'http://127.0.0.1:8080' }));
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url === '/api/v1/links' && init?.method === 'POST') {
        count += 1;
        return jsonResponse(
          {
            code: count === 1 ? 'New12345' : 'Qck67890',
            url: count === 1 ? 'https://example.com/fresh' : 'https://example.com/quick',
            status: 'active',
            created_at: '2026-11-23T08:10:00Z',
            clicks: 0,
            clicks_today: 0,
          },
          201,
        );
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({
          items:
            count > 0
              ? [
                  {
                    code: count === 1 ? 'New12345' : 'Qck67890',
                    url: count === 1 ? 'https://example.com/fresh' : 'https://example.com/quick',
                    status: 'active',
                    created_at: '2026-11-23T08:10:00Z',
                    clicks: 0,
                    clicks_today: 0,
                  },
                ]
              : [],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, { orgId: 3, role: 'member' });

    await screen.findByText('当前组织还没有短链');
    await user.click(screen.getByRole('button', { name: '创建短链' }));

    const urlInput = await screen.findByLabelText('目标网址');
    await user.click(screen.getByRole('button', { name: '自定义' }));
    const customExpiryInput = screen.getByLabelText('有效期设置');
    expect(customExpiryInput).toHaveAttribute('type', 'datetime-local');
    expect(
      (customExpiryInput as HTMLInputElement).value > (customExpiryInput as HTMLInputElement).min,
    ).toBe(true);
    await user.click(screen.getByRole('button', { name: '永不过期' }));

    await user.type(urlInput, 'https://example.com/fresh');
    await user.click(screen.getByRole('button', { name: '生成短链' }));

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links',
        expect.objectContaining({
          method: 'POST',
          body: JSON.stringify({ url: 'https://example.com/fresh' }),
        }),
      );
    });

    expect(await screen.findByText('短链已生成')).toBeInTheDocument();
    expect(screen.getByTestId('created-short-url')).toHaveTextContent(
      'http://127.0.0.1:8080/r/New12345',
    );
    await user.click(screen.getByRole('button', { name: '完成' }));
    expect(await screen.findByText('127.0.0.1:8080/r/New12345')).toBeInTheDocument();

    // 使用顶部极速缩短框快速缩短（零延迟不触发 fetch-title，且携带 Idempotency-Key）
    await user.type(screen.getByLabelText('极速缩短长链接'), 'https://example.com/quick');
    await user.click(screen.getByRole('button', { name: /立即缩短/ }));

    expect(await screen.findByText('已生成：')).toBeInTheDocument();
    expect(
      screen.getByRole('link', { name: 'http://127.0.0.1:8080/r/Qck67890' }),
    ).toBeInTheDocument();
    const quickPostCall = fetchSpy.mock.calls.find(
      ([u, i]) =>
        String(u) === '/api/v1/links' &&
        i?.method === 'POST' &&
        String(i?.body).includes('https://example.com/quick'),
    );
    expect(quickPostCall).toBeDefined();
    expect(
      (quickPostCall?.[1]?.headers as Record<string, string> | undefined)?.['Idempotency-Key'],
    ).toBeTruthy();
    expect(fetchSpy.mock.calls.some(([u]) => String(u) === '/api/v1/links/fetch-title')).toBe(
      false,
    );
  });

  it('deduplicates overlapping items across cursor pages and does not render banned url as link', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url.includes('cursor=p2')) {
        return jsonResponse({
          items: [
            {
              code: 'Dup11111',
              url: 'https://example.com/dup',
              status: 'active',
              created_at: '2026-11-23T08:00:00Z',
              clicks: 12,
              clicks_today: 2,
            },
            {
              code: 'Ban22222',
              url: 'https://evil.example/phish',
              status: 'banned',
              ban_reason: 'phishing',
              created_at: '2026-11-23T07:00:00Z',
              clicks: 3,
              clicks_today: 1,
            },
          ],
        });
      }
      return jsonResponse({
        items: [
          {
            code: 'Dup11111',
            url: 'https://example.com/dup',
            status: 'active',
            created_at: '2026-11-23T08:00:00Z',
            clicks: 10,
            clicks_today: 1,
          },
        ],
        next_cursor: 'p2',
      });
    });

    renderWithOrg(<LinksPage />, { orgId: 2, role: 'member' });
    expect(await screen.findByText('/r/Dup11111')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '加载更多短链' }));
    expect(await screen.findByText('https://evil.example/phish')).toBeInTheDocument();
    expect(screen.getAllByText('/r/Dup11111')).toHaveLength(1);
    expect(
      screen.queryByRole('link', { name: 'https://evil.example/phish' }),
    ).not.toBeInTheDocument();
  });

  it('filters links by status pills and debounced server search q, supports exact code bar, and resets on clear', async () => {
    const user = userEvent.setup();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url.includes('q=missing')) {
        return jsonResponse({ items: [] });
      }
      if (url.includes('status=banned') && url.includes('q=phish')) {
        return jsonResponse({
          items: [
            {
              code: 'Ban77777',
              url: 'https://evil.example/phish',
              status: 'banned',
              ban_reason: 'phishing',
              created_at: '2026-11-23T07:00:00Z',
              clicks: 0,
              clicks_today: 0,
            },
          ],
        });
      }
      if (url.includes('status=banned')) {
        return jsonResponse({
          items: [
            {
              code: 'Ban77777',
              url: 'https://evil.example/phish',
              status: 'banned',
              ban_reason: 'phishing',
              created_at: '2026-11-23T07:00:00Z',
              clicks: 0,
              clicks_today: 0,
            },
          ],
        });
      }
      return jsonResponse({
        items: [
          {
            code: 'Actv1234',
            url: 'https://example.com/ok',
            status: 'active',
            created_at: '2026-11-23T08:00:00Z',
            clicks: 5,
            clicks_today: 1,
          },
        ],
      });
    });

    renderWithOrg(<LinksPage />, { orgId: 9, role: 'owner' });
    expect(await screen.findByText('/r/Actv1234')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '已封禁' }));
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links?limit=20&sort=id&status=banned',
        expect.anything(),
      );
    });
    expect(await screen.findByText('/r/Ban77777')).toBeInTheDocument();

    await user.type(screen.getByLabelText('搜索短链'), 'phish');
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links?limit=20&sort=id&status=banned&q=phish',
        expect.anything(),
      );
    });

    await user.clear(screen.getByLabelText('搜索短链'));
    await user.type(screen.getByLabelText('搜索短链'), 'AbC12345');
    expect(await screen.findByRole('button', { name: /直达 \/r\/AbC12345/ })).toBeInTheDocument();

    await user.clear(screen.getByLabelText('搜索短链'));
    await user.type(screen.getByLabelText('搜索短链'), 'missing');
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links?limit=20&sort=id&status=banned&q=missing',
        expect.anything(),
      );
    });
    expect(await screen.findByText('未找到匹配的短链')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '清空筛选' }));
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenLastCalledWith(
        '/api/v1/links?limit=20&sort=id',
        expect.anything(),
      );
    });
    expect(await screen.findByText('/r/Actv1234')).toBeInTheDocument();
  });

  it('hides clicks summary, click sort options, click badge, and stats menu when analytics is disabled', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload({ analytics: false }));
      }
      return jsonResponse({
        items: [
          {
            code: 'Lite1234',
            url: 'https://example.com/lite',
            status: 'active',
            created_at: '2026-11-23T08:00:00Z',
          },
        ],
      });
    });

    renderWithOrg(<LinksPage />, { orgId: 1, role: 'owner' });

    expect(await screen.findByText('/r/Lite1234')).toBeInTheDocument();
    await waitFor(() => {
      expect(screen.queryByText(/今日点击/)).not.toBeInTheDocument();
    });
    expect(screen.queryByText('次点击')).not.toBeInTheDocument();
    await user.click(screen.getByRole('combobox', { name: '排序方式' }));
    expect(screen.queryByRole('option', { name: '按累计点击' })).not.toBeInTheDocument();
    expect(screen.queryByRole('option', { name: '按今日点击' })).not.toBeInTheDocument();
    expect(screen.queryByRole('option', { name: '按访客数' })).not.toBeInTheDocument();
    await user.keyboard('{Escape}');

    await user.click(screen.getByRole('button', { name: '操作 Lite1234' }));
    expect(await screen.findByRole('menuitem', { name: /查看二维码/ })).toBeInTheDocument();
    expect(screen.queryByRole('menuitem', { name: /查看点击统计/ })).not.toBeInTheDocument();
    expect(screen.getByRole('menuitem', { name: /查看操作历史/ })).toBeInTheDocument();
  });

  it('conservatively hides click controls while capabilities fails or is pending', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({ code: 'INTERNAL_ERROR', message: 'internal error' }, 500);
      }
      return jsonResponse({
        items: [
          {
            code: 'Pend1234',
            url: 'https://example.com/pending',
            status: 'active',
            created_at: '2026-11-23T08:00:00Z',
            clicks: 5,
            clicks_today: 1,
          },
        ],
      });
    });

    renderWithOrg(<LinksPage />, { orgId: 1, role: 'owner' });

    expect(await screen.findByText('/r/Pend1234')).toBeInTheDocument();
    expect(screen.queryByText(/今日点击/)).not.toBeInTheDocument();
    expect(screen.queryByText('次点击')).not.toBeInTheDocument();
    await user.click(screen.getByRole('combobox', { name: '排序方式' }));
    expect(screen.queryByRole('option', { name: '按累计点击' })).not.toBeInTheDocument();
    expect(screen.queryByRole('option', { name: '按今日点击' })).not.toBeInTheDocument();
    await user.keyboard('{Escape}');

    await user.click(screen.getByRole('button', { name: '操作 Pend1234' }));
    expect(await screen.findByRole('menuitem', { name: /查看二维码/ })).toBeInTheDocument();
    expect(screen.queryByRole('menuitem', { name: /查看点击统计/ })).not.toBeInTheDocument();
  });

  it('syncs search input and hides direct-lookup banner when external navigation clears q', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      return jsonResponse({ items: [] });
    });

    renderWithOrg(
      <>
        <NavLink to={routes.orgLinks(9)}>重置菜单</NavLink>
        <LinksPage />
      </>,
      { orgId: 9, role: 'owner', route: `${routes.orgLinks(9)}?q=AbC12345` },
    );

    expect(screen.getByLabelText('搜索短链')).toHaveValue('AbC12345');
    expect(await screen.findByRole('button', { name: /直达 \/r\/AbC12345/ })).toBeInTheDocument();

    await user.click(screen.getByRole('link', { name: '重置菜单' }));

    expect(screen.getByLabelText('搜索短链')).toHaveValue('');
    expect(screen.queryByRole('button', { name: /直达 \/r\/AbC12345/ })).not.toBeInTheDocument();
  });

  it('displays title, created_by, prefetches detail on hover/focus, and rolls back optimistic disable on failure', async () => {
    const user = userEvent.setup();
    let rejectPatch!: (reason?: unknown) => void;
    const patchPromise = new Promise<Response>((_resolve, reject) => {
      rejectPatch = reject;
    });
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/links/Opt11111' && init?.method === 'PATCH') {
        return patchPromise;
      }
      if (url === '/api/v1/links/Opt11111') {
        return jsonResponse({
          code: 'Opt11111',
          url: 'https://example.com/opt',
          title: '春招官网',
          version: 2,
          status: 'active',
          created_by: { id: 7, name: 'Alice', email: 'alice@example.com' },
          created_at: '2026-11-28T08:00:00Z',
          clicks: 5,
          clicks_today: 1,
        });
      }
      return jsonResponse({
        items: [
          {
            code: 'Opt11111',
            url: 'https://example.com/opt',
            title: '春招官网',
            version: 2,
            status: 'active',
            created_by: { id: 7, name: 'Alice', email: 'alice@example.com' },
            created_at: '2026-11-28T08:00:00Z',
            clicks: 5,
            clicks_today: 1,
          },
        ],
      });
    });

    renderWithOrg(<LinksPage />, { orgId: 4, role: 'owner' });

    expect(await screen.findByText('春招官网')).toBeInTheDocument();
    expect(screen.getByText('Alice')).toBeInTheDocument();

    await user.hover(screen.getByRole('link', { name: /5.*次点击/ }));
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links/Opt11111',
        expect.objectContaining({ credentials: 'same-origin' }),
      );
    });

    await user.click(screen.getByRole('button', { name: '操作 Opt11111' }));
    await user.click(await screen.findByRole('menuitem', { name: /停用短链/ }));

    // 乐观更新立即把状态切成已停用（筛选标签 1 个 + 状态徽章 1 个 = 2 个）
    expect(screen.getAllByText('已停用')).toHaveLength(2);
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links/Opt11111',
        expect.objectContaining({
          method: 'PATCH',
          body: JSON.stringify({ disabled: true, expected_version: 2 }),
        }),
      );
    });

    // 请求失败后自动回滚回活跃态（状态徽章消失，只剩筛选标签）
    rejectPatch(new TypeError('Failed to fetch'));
    await waitFor(() => {
      expect(screen.getAllByText('已停用')).toHaveLength(1);
    });
  });

  it('handles 409 edit conflict by pulling latest and overwriting with latest version', async () => {
    const user = userEvent.setup();
    let serverVersion = 1;
    let serverUrl = 'https://example.com/v1';
    let serverTitle = '初始标题';

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/links/Con12345?domain_id=0' && init?.method === 'PATCH') {
        const body = JSON.parse(String(init.body)) as {
          url?: string;
          title?: string;
          expected_version?: number;
        };
        if (body.expected_version === 1) {
          serverVersion = 2;
          serverUrl = 'https://example.com/teammate';
          serverTitle = '队友已改';
          return jsonResponse(
            { code: 'LINK_VERSION_CONFLICT', message: 'link version conflict' },
            409,
          );
        }
        serverUrl = body.url ?? serverUrl;
        serverTitle = body.title ?? serverTitle;
        serverVersion += 1;
        return jsonResponse({
          code: 'Con12345',
          url: serverUrl,
          title: serverTitle,
          version: serverVersion,
          status: 'active',
          created_at: '2026-11-28T08:00:00Z',
          clicks: 0,
          clicks_today: 0,
        });
      }
      if (url === '/api/v1/links/Con12345?domain_id=0') {
        return jsonResponse({
          code: 'Con12345',
          url: 'https://example.com/teammate',
          title: '队友已改',
          version: 2,
          status: 'active',
          created_at: '2026-11-28T08:00:00Z',
          clicks: 0,
          clicks_today: 0,
        });
      }
      return jsonResponse({
        items: [
          {
            code: 'Con12345',
            url: serverUrl,
            title: serverTitle,
            version: serverVersion,
            status: 'active',
            created_at: '2026-11-28T08:00:00Z',
            clicks: 0,
            clicks_today: 0,
          },
        ],
      });
    });

    renderWithOrg(<LinksPage />, { orgId: 6, role: 'member' });
    await screen.findByText('/r/Con12345');

    await user.click(screen.getByRole('button', { name: '操作 Con12345' }));
    await user.click(await screen.findByRole('menuitem', { name: /编辑目标网址/ }));

    const urlInput = await screen.findByLabelText('目标网址');
    const titleInput = screen.getByLabelText('标题 / 备注（可选）');
    await user.clear(urlInput);
    await user.type(urlInput, 'https://example.com/mine');
    await user.clear(titleInput);
    await user.type(titleInput, '我的修改');
    await user.click(screen.getByRole('button', { name: '保存修改' }));

    expect(await screen.findByText('检测到并发修改冲突（版本已过期）')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '拉取最新内容' }));
    await waitFor(() => {
      expect(screen.getByLabelText('目标网址')).toHaveValue('https://example.com/teammate');
      expect(screen.getByLabelText('标题 / 备注（可选）')).toHaveValue('队友已改');
    });

    await user.click(screen.getByRole('button', { name: '用我的修改覆盖' }));
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links/Con12345?domain_id=0',
        expect.objectContaining({
          method: 'PATCH',
          body: JSON.stringify({
            url: 'https://example.com/mine',
            title: '我的修改',
            expected_version: 2,
          }),
        }),
      );
    });
  });

  it('switches to ?trashed=1 recycle bin, restores and permanently deletes links', async () => {
    const user = userEvent.setup();
    let restored = false;
    let purged = false;
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/links/Trsh1111/restore' && init?.method === 'POST') {
        restored = true;
        return jsonResponse({
          code: 'Trsh1111',
          url: 'https://example.com/restore',
          version: 2,
          status: 'active',
          created_at: '2026-11-28T08:00:00Z',
        });
      }
      if (url === '/api/v1/links/Trsh2222/permanent' && init?.method === 'DELETE') {
        purged = true;
        return new Response(null, { status: 204 });
      }
      if (url.includes('trashed=1')) {
        const trashedItems = [
          ...(!restored
            ? [
                {
                  code: 'Trsh1111',
                  url: 'https://example.com/restore',
                  title: '待恢复链接',
                  version: 1,
                  status: 'active',
                  deleted_at: '2026-11-28T09:00:00Z',
                  created_at: '2026-11-28T08:00:00Z',
                  clicks: 8,
                  clicks_today: 0,
                },
              ]
            : []),
          ...(!purged
            ? [
                {
                  code: 'Trsh2222',
                  url: 'https://example.com/purge',
                  version: 1,
                  status: 'active',
                  deleted_at: '2026-11-27T09:00:00Z',
                  created_at: '2026-11-27T08:00:00Z',
                  clicks: 1,
                  clicks_today: 0,
                },
              ]
            : []),
        ];
        return jsonResponse({ items: trashedItems });
      }
      return jsonResponse({
        items: [
          {
            code: 'Live1111',
            url: 'https://example.com/live',
            version: 1,
            status: 'active',
            created_at: '2026-11-28T08:00:00Z',
            clicks: 2,
            clicks_today: 0,
          },
        ],
      });
    });

    renderWithOrg(<LinksPage />, { orgId: 5, role: 'owner' });
    await screen.findByText('/r/Live1111');

    await user.click(screen.getByRole('button', { name: '回收站' }));

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith('/api/v1/links?limit=20&trashed=1', expect.anything());
    });
    expect(await screen.findByText('待恢复链接')).toBeInTheDocument();
    expect(screen.queryByLabelText('极速缩短长链接')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('排序方式')).not.toBeInTheDocument();

    const restoreBtns = screen.getAllByRole('button', { name: '恢复' });
    await user.click(restoreBtns[0]!);
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links/Trsh1111/restore',
        expect.objectContaining({ method: 'POST' }),
      );
    });
    await waitFor(() => {
      expect(screen.queryByText('待恢复链接')).not.toBeInTheDocument();
    });

    await user.click(screen.getByRole('button', { name: '彻底删除' }));
    await user.click(await screen.findByRole('button', { name: '确认彻底删除' }));
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links/Trsh2222/permanent',
        expect.objectContaining({ method: 'DELETE' }),
      );
    });
  });

  it('manages tags, quick-creates tag while creating link, and filters by multiple tags (all/any)', async () => {
    const user = userEvent.setup();
    const tagsState = [
      {
        id: 1,
        name: '促销',
        color: 'peach',
        link_count: 1,
        created_at: '2026-11-28T08:00:00Z',
        updated_at: '2026-11-28T08:00:00Z',
      },
      {
        id: 2,
        name: '官网',
        color: 'mint',
        link_count: 1,
        created_at: '2026-11-28T08:00:00Z',
        updated_at: '2026-11-28T08:00:00Z',
      },
    ];
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/tags' && (!init?.method || init.method === 'GET')) {
        return jsonResponse({ items: tagsState });
      }
      if (url === '/api/v1/tags' && init?.method === 'POST') {
        const body = JSON.parse(String(init.body)) as { name: string; color?: string };
        const created = {
          id: tagsState.length + 1,
          name: body.name,
          color: body.color ?? 'slate',
          link_count: 0,
          created_at: '2026-11-28T08:10:00Z',
          updated_at: '2026-11-28T08:10:00Z',
        };
        tagsState.push(created);
        return jsonResponse(created, 201);
      }
      if (url === '/api/v1/tags/2' && init?.method === 'DELETE') {
        const idx = tagsState.findIndex((t) => t.id === 2);
        if (idx >= 0) tagsState.splice(idx, 1);
        return new Response(null, { status: 204 });
      }
      if (url === '/api/v1/links' && init?.method === 'POST') {
        return jsonResponse(
          {
            code: 'Tagged11',
            url: 'https://example.com/tagged',
            version: 1,
            status: 'active',
            created_at: '2026-11-28T08:12:00Z',
            tags: [
              { id: 1, name: '促销', color: 'peach' },
              { id: 3, name: '双十一', color: 'yellow' },
            ],
            clicks: 0,
            clicks_today: 0,
          },
          201,
        );
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({
          items: [
            {
              code: 'Home1111',
              url: 'https://example.com/home',
              version: 1,
              status: 'active',
              created_at: '2026-11-28T08:00:00Z',
              tags: [
                { id: 1, name: '促销', color: 'peach' },
                { id: 2, name: '官网', color: 'mint' },
              ],
              clicks: 3,
              clicks_today: 1,
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, { orgId: 7, role: 'owner' });
    expect(await screen.findByText('/r/Home1111')).toBeInTheDocument();

    // 1. 打开标签筛选下拉菜单并执行多标签交集/并集筛选
    await user.click(screen.getByRole('button', { name: '标签筛选' }));
    await user.click(await screen.findByRole('menuitem', { name: /#促销/ }));
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links?limit=20&sort=id&tag_id=1',
        expect.anything(),
      );
    });

    await user.click(await screen.findByRole('menuitem', { name: /#官网/ }));
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links?limit=20&sort=id&tag_id=1%2C2',
        expect.anything(),
      );
    });
    await user.keyboard('{Escape}');

    await user.click(screen.getByRole('button', { name: '任一匹配' }));
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links?limit=20&sort=id&tag_id=1%2C2&tag_mode=any',
        expect.anything(),
      );
    });

    await user.click(screen.getByRole('button', { name: '清空标签' }));

    // 2. 创建短链弹窗内快捷新建标签并绑定现有 + 新建标签
    await user.click(screen.getByRole('button', { name: /创建短链/ }));
    await user.type(await screen.findByLabelText('目标网址'), 'https://example.com/tagged');
    await user.click(screen.getByRole('button', { name: '新建标签' }));
    await user.type(screen.getByLabelText('快捷新建标签名称'), '双十一');
    await user.click(screen.getByRole('button', { name: '添加并选中' }));

    const formTagGroup = screen.getByRole('group', { name: '选择短链标签' });
    const formSaleBtn = Array.from(formTagGroup.querySelectorAll('button')).find((b) =>
      b.textContent?.includes('#促销'),
    )!;
    await user.click(formSaleBtn);
    await user.click(screen.getByRole('button', { name: '生成短链' }));

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links',
        expect.objectContaining({
          method: 'POST',
          body: JSON.stringify({ url: 'https://example.com/tagged', tag_ids: [3, 1] }),
        }),
      );
    });
    expect(await screen.findByText('短链已生成')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '完成' }));

    // 3. 选中 #官网 筛选后通过菜单打开管理标签弹窗删除，URL 筛选应自动剔除已删标签
    await user.click(screen.getByRole('button', { name: '标签筛选' }));
    await user.click(await screen.findByRole('menuitem', { name: /#官网/ }));
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links?limit=20&sort=id&tag_id=2',
        expect.anything(),
      );
    });
    fetchSpy.mockClear();

    await user.click(await screen.findByRole('menuitem', { name: /管理标签/ }));
    expect(await screen.findByText('管理组织标签')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '删除标签 官网' }));
    await user.click(await screen.findByRole('button', { name: '确认删除' }));
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/tags/2',
        expect.objectContaining({ method: 'DELETE' }),
      );
      expect(fetchSpy).toHaveBeenCalledWith('/api/v1/links?limit=20&sort=id', expect.anything());
    });
  });

  it('does not render empty state alongside error alert when links query fails', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({ code: 'INTERNAL_ERROR', message: 'search failed' }, 500);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, { orgId: 2, role: 'owner' });

    expect(await screen.findByText(/加载短链失败/)).toBeInTheDocument();
    expect(screen.queryByText('当前组织还没有短链')).not.toBeInTheDocument();
    expect(screen.queryByText('未找到匹配的短链')).not.toBeInTheDocument();
  });

  it('soft-deletes immediately without confirm dialog and supports toast undo restore', async () => {
    const user = userEvent.setup();
    const toastSpy = vi.spyOn(toast, 'success');
    let deleted = false;
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url === '/api/v1/links/Soft1111' && init?.method === 'DELETE') {
        deleted = true;
        return new Response(null, { status: 204 });
      }
      if (url === '/api/v1/links/Soft1111/restore' && init?.method === 'POST') {
        deleted = false;
        return jsonResponse({
          code: 'Soft1111',
          url: 'https://example.com/soft',
          version: 2,
          status: 'active',
          created_at: '2026-11-28T08:00:00Z',
        });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({
          items: deleted
            ? []
            : [
                {
                  code: 'Soft1111',
                  url: 'https://example.com/soft',
                  version: 1,
                  status: 'active',
                  created_at: '2026-11-28T08:00:00Z',
                  clicks: 0,
                  clicks_today: 0,
                },
              ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, { orgId: 4, role: 'owner' });
    expect(await screen.findByText('/r/Soft1111')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '操作 Soft1111' }));
    await user.click(await screen.findByRole('menuitem', { name: /移入回收站/ }));

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links/Soft1111',
        expect.objectContaining({ method: 'DELETE' }),
      );
    });
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument();

    const deleteToastCall = toastSpy.mock.calls.find(
      ([msg]) => typeof msg === 'string' && msg.includes('/r/Soft1111'),
    );
    expect(deleteToastCall).toBeDefined();
    const toastOpts = deleteToastCall?.[1] as {
      action?: { label?: string; onClick?: () => void };
    };
    expect(toastOpts?.action?.label).toBe('撤销');
    toastOpts?.action?.onClick?.();

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links/Soft1111/restore',
        expect.objectContaining({ method: 'POST' }),
      );
    });
  });

  it('fills quick-shorten input via window Omni-Paste for http(s) URL', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, { orgId: 2, role: 'owner' });
    expect(await screen.findByText('当前组织还没有短链')).toBeInTheDocument();

    const pasteEvent = new Event('paste', { bubbles: true, cancelable: true });
    Object.defineProperty(pasteEvent, 'clipboardData', {
      value: {
        getData: (type: string) => (type === 'text' ? 'https://paste.example.com/promo' : ''),
      },
    });
    window.dispatchEvent(pasteEvent);

    await waitFor(() => {
      expect(screen.getByLabelText('极速缩短长链接')).toHaveValue(
        'https://paste.example.com/promo',
      );
    });
  });

  it('navigates to link detail when clicking card body while ignoring inner buttons/tags and disabling click in recycle bin', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({
          items: [
            {
              id: 4,
              name: '文档',
              color: 'mint',
              link_count: 1,
              created_at: '2026-11-28T08:00:00Z',
              updated_at: '2026-11-28T08:00:00Z',
            },
          ],
        });
      }
      if (url.includes('trashed=1')) {
        return jsonResponse({
          items: [
            {
              code: 'Del99999',
              url: 'https://example.com/deleted',
              title: '已归档文档',
              status: 'active',
              deleted_at: '2026-11-28T09:00:00Z',
              created_at: '2026-11-28T08:00:00Z',
              clicks: 0,
              clicks_today: 0,
            },
          ],
        });
      }
      return jsonResponse({
        items: [
          {
            code: 'Nav11111',
            url: 'https://docs.example.com/guide',
            title: '设计系统规范',
            status: 'active',
            created_at: '2026-11-28T08:00:00Z',
            tags: [{ id: 4, name: '文档', color: 'mint' }],
            clicks: 9,
            clicks_today: 2,
          },
        ],
      });
    });

    const { Route, Routes } = await import('react-router');
    renderWithOrg(
      <Routes>
        <Route path="/orgs/:orgId/links" element={<LinksPage />} />
        <Route
          path="/orgs/:orgId/links/:code"
          element={<div data-testid="detail-route">detail ok</div>}
        />
      </Routes>,
      { orgId: 2, role: 'owner', route: routes.orgLinks(2) },
    );

    expect(await screen.findByText('设计系统规范')).toBeInTheDocument();

    // 点击卡片内部复制按钮或操作菜单不应触发整卡跳转。
    await user.click(screen.getByRole('button', { name: '复制短链 Nav11111' }));
    expect(screen.queryByTestId('detail-route')).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '操作 Nav11111' }));
    expect(await screen.findByRole('menuitem', { name: /查看点击统计/ })).toBeInTheDocument();
    await user.keyboard('{Escape}');
    expect(screen.queryByTestId('detail-route')).not.toBeInTheDocument();

    // 切入回收站查看退件暂存横幅与邮戳，点击已归档卡片标题不跳详情。
    await user.click(screen.getByRole('button', { name: '回收站' }));
    expect(await screen.findByText('退件暂存箱')).toBeInTheDocument();
    expect(screen.getByText('已归档')).toBeInTheDocument();
    await user.click(screen.getByText('已归档文档'));
    expect(screen.queryByTestId('detail-route')).not.toBeInTheDocument();

    // 切回正常列表后点击卡片标题区，整卡跳转至详情路由。
    await user.click(screen.getByRole('button', { name: '短链列表' }));
    await user.click(await screen.findByText('设计系统规范'));
    expect(await screen.findByTestId('detail-route')).toBeInTheDocument();
  });

  it('shows 重置筛选 button only when two or more filters are active and clears all filters on click', async () => {
    const user = userEvent.setup();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({
          items: [{ id: 1, name: '促销', color: 'yellow' }],
        });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({
          items: [
            {
              code: 'Dis11111',
              url: 'https://example.com/disabled',
              version: 1,
              status: 'disabled',
              created_at: '2026-11-28T08:00:00Z',
              clicks: 0,
              clicks_today: 0,
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, {
      orgId: 13,
      role: 'owner',
      route: `${routes.orgLinks(13)}?status=disabled`,
    });

    expect(await screen.findByText('/r/Dis11111')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重置筛选' })).not.toBeInTheDocument();

    // 叠加第二个筛选条件（标签）后应出现「重置筛选」
    await user.click(screen.getByRole('button', { name: '标签筛选' }));
    await user.click(await screen.findByRole('menuitem', { name: /#促销/ }));
    await user.keyboard('{Escape}');

    const resetBtn = await screen.findByRole('button', { name: '重置筛选' });
    await user.click(resetBtn);

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith('/api/v1/links?limit=20&sort=id', expect.anything());
    });
    expect(screen.getByRole('button', { name: '全部' })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.queryByRole('button', { name: '重置筛选' })).not.toBeInTheDocument();
  });
});

describe('LinksPage C3 features', () => {
  beforeEach(() => {
    Object.defineProperty(window, 'scrollTo', {
      value: vi.fn(),
      writable: true,
      configurable: true,
    });
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('virtualizes large link lists with useWindowVirtualizer', async () => {
    const items = Array.from({ length: 120 }, (_, idx) => {
      const n = String(idx + 1).padStart(4, '0');
      return {
        code: `Virt${n}`,
        url: `https://example.com/item/${n}`,
        title: `虚拟列表短链 ${n}`,
        version: 1,
        status: 'active',
        created_at: '2026-11-28T08:00:00Z',
        clicks: idx,
        clicks_today: 0,
      };
    });

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({ items });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, { orgId: 6, role: 'owner' });
    expect(await screen.findByText('/r/Virt0001')).toBeInTheDocument();

    const renderedCheckboxes = screen.getAllByRole('checkbox', { name: /^选择短链 / });
    expect(renderedCheckboxes.length).toBeGreaterThan(0);
    expect(renderedCheckboxes.length).toBeLessThan(40);
    expect(screen.queryByRole('button', { name: '全选已加载' })).not.toBeInTheDocument();
    expect(screen.queryByText('/r/Virt0120')).not.toBeInTheDocument();
  });

  it('exports CSV carrying active filter parameters', async () => {
    const user = userEvent.setup();
    const createUrlSpy = vi.fn(() => 'blob:links-export');
    const revokeUrlSpy = vi.fn();
    Object.defineProperty(URL, 'createObjectURL', {
      value: createUrlSpy,
      writable: true,
      configurable: true,
    });
    Object.defineProperty(URL, 'revokeObjectURL', {
      value: revokeUrlSpy,
      writable: true,
      configurable: true,
    });
    const clickSpy = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(() => undefined);

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({
          items: [
            { id: 1, name: '促销', color: 'yellow' },
            { id: 2, name: '渠道', color: 'mint' },
          ],
        });
      }
      if (url.startsWith('/api/v1/links/export')) {
        return new Response('code,url\nExp11111,https://example.com\n', {
          status: 200,
          headers: {
            'Content-Type': 'text/csv; charset=utf-8',
            'Content-Disposition': 'attachment; filename="links-export.csv"',
          },
        });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, {
      orgId: 7,
      role: 'owner',
      route: `${routes.orgLinks(7)}?status=disabled&q=promo&tag=1,2&tag_mode=any`,
    });

    await screen.findByText('未找到匹配的短链');
    await user.click(screen.getByRole('button', { name: '更多操作' }));
    await user.click(await screen.findByRole('menuitem', { name: '导出 CSV' }));

    await waitFor(() => {
      const call = fetchSpy.mock.calls.find(([input]) =>
        String(input).startsWith('/api/v1/links/export'),
      );
      expect(call).toBeDefined();
      const params = new URL(String(call?.[0]), 'http://localhost').searchParams;
      expect(params.get('status')).toBe('disabled');
      expect(params.get('q')).toBe('promo');
      expect(params.get('tag_id')).toBe('1,2');
      expect(params.get('tag_mode')).toBe('any');
      expect(call?.[1]).toMatchObject({
        headers: expect.objectContaining({ 'X-Org-ID': '7' }),
      });
    });

    expect(createUrlSpy).toHaveBeenCalledTimes(1);
    expect(clickSpy).toHaveBeenCalledTimes(1);
  });

  it('supports multi-select bulk disable with partial-failure banner, undo toast, and trash permanent delete confirm', async () => {
    const user = userEvent.setup();
    const toastSpy = vi.spyOn(toast, 'success');
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url === '/api/v1/links/bulk' && init?.method === 'POST') {
        const body = JSON.parse(String(init.body)) as { action: string; codes: string[] };
        if (body.action === 'disable') {
          return jsonResponse({
            action: 'disable',
            requested: 2,
            succeeded_count: 1,
            failed_count: 1,
            succeeded_codes: ['Bulk1111'],
            failed: [{ code: 'Bulk2222', error_code: 'LINK_BANNED', message: 'banned' }],
          });
        }
        return jsonResponse({
          action: body.action,
          requested: body.codes.length,
          succeeded_count: body.codes.length,
          failed_count: 0,
          succeeded_codes: body.codes,
          failed: [],
        });
      }
      if (url.includes('trashed=1')) {
        return jsonResponse({
          items: [
            {
              code: 'TrshA111',
              url: 'https://example.com/a',
              version: 1,
              status: 'active',
              deleted_at: '2026-11-28T09:00:00Z',
              created_at: '2026-11-28T08:00:00Z',
              clicks: 0,
              clicks_today: 0,
            },
            {
              code: 'TrshB222',
              url: 'https://example.com/b',
              version: 1,
              status: 'active',
              deleted_at: '2026-11-28T09:00:00Z',
              created_at: '2026-11-28T08:00:00Z',
              clicks: 0,
              clicks_today: 0,
            },
          ],
        });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({
          items: [
            {
              code: 'Bulk1111',
              url: 'https://example.com/1',
              version: 1,
              status: 'active',
              created_at: '2026-11-28T08:00:00Z',
              clicks: 0,
              clicks_today: 0,
            },
            {
              code: 'Bulk2222',
              url: 'https://bad.example.com/2',
              version: 1,
              status: 'banned',
              ban_reason: 'phishing',
              created_at: '2026-11-28T08:00:00Z',
              clicks: 0,
              clicks_today: 0,
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, { orgId: 8, role: 'owner' });
    expect(await screen.findByText('/r/Bulk1111')).toBeInTheDocument();

    await user.click(screen.getByRole('checkbox', { name: '选择短链 Bulk1111' }));
    await user.click(screen.getByRole('checkbox', { name: '选择短链 Bulk2222' }));

    const bar = screen.getByRole('region', { name: '批量操作栏' });
    expect(bar).toHaveTextContent('已选 2 条');

    await user.click(screen.getByRole('button', { name: '停用' }));

    const banner = await screen.findByRole('alert');
    expect(banner).toHaveTextContent('批量停用部分完成：成功 1 条，失败 1 条');
    expect(banner).toHaveTextContent('/r/Bulk2222');
    expect(banner).toHaveTextContent('该短链因触发安全风控已被平台封禁');

    const bulkToast = toastSpy.mock.calls.find(
      ([msg]) => typeof msg === 'string' && msg.includes('批量停用完成'),
    );
    expect(bulkToast).toBeDefined();
    const toastOpts = bulkToast?.[1] as { action?: { label?: string; onClick?: () => void } };
    expect(toastOpts?.action?.label).toBe('撤销');
    toastOpts?.action?.onClick?.();

    await waitFor(() => {
      const undoCall = fetchSpy.mock.calls.find(
        ([u, init]) =>
          String(u) === '/api/v1/links/bulk' && JSON.parse(String(init?.body)).action === 'enable',
      );
      expect(undoCall).toBeDefined();
      expect(JSON.parse(String(undoCall?.[1]?.body))).toEqual({
        action: 'enable',
        codes: ['Bulk1111'],
        domain_id: 0,
      });
    });

    await user.click(screen.getByRole('button', { name: '回收站' }));
    expect(await screen.findByText('/r/TrshA111')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '更多操作' }));
    await user.click(await screen.findByRole('menuitem', { name: '批量选择' }));

    const trashBulkBar = await screen.findByRole('region', { name: '批量操作栏' });
    await user.click(within(trashBulkBar).getByRole('button', { name: '全选已加载' }));
    await user.click(within(trashBulkBar).getByRole('button', { name: '彻底删除' }));

    const dialog = await screen.findByRole('alertdialog');
    expect(dialog).toHaveTextContent('彻底删除选中的 2 条短链？');
    expect(
      fetchSpy.mock.calls.some(
        ([u, init]) =>
          String(u) === '/api/v1/links/bulk' &&
          JSON.parse(String(init?.body)).action === 'permanent_delete',
      ),
    ).toBe(false);

    await user.click(screen.getByRole('button', { name: '确认彻底删除' }));
    await waitFor(() => {
      const purgeCall = fetchSpy.mock.calls.find(
        ([u, init]) =>
          String(u) === '/api/v1/links/bulk' &&
          JSON.parse(String(init?.body)).action === 'permanent_delete',
      );
      expect(purgeCall).toBeDefined();
      expect(JSON.parse(String(purgeCall?.[1]?.body))).toEqual({
        action: 'permanent_delete',
        codes: ['TrshA111', 'TrshB222'],
        domain_id: 0,
      });
    });
  });

  it('opens BulkImportDialog when clicking 批量导入 CSV… in more menu', async () => {
    const user = userEvent.setup();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url.startsWith('/api/v1/link-imports')) {
        return jsonResponse({ items: [] });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, { orgId: 9, role: 'owner' });
    expect(await screen.findByText('当前组织还没有短链')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '更多操作' }));
    await user.click(await screen.findByRole('menuitem', { name: '批量导入 CSV…' }));
    expect(await screen.findByText('CSV 批量导入短链')).toBeInTheDocument();

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith('/api/v1/link-imports?limit=20', expect.anything());
    });
  });

  it('toggles card selection instead of navigating during selection mode and exits on Escape', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({
          items: [
            {
              code: 'SelA1111',
              url: 'https://example.com/a',
              title: '卡片一',
              version: 1,
              status: 'active',
              created_at: '2026-11-28T08:00:00Z',
              clicks: 3,
              clicks_today: 1,
            },
            {
              code: 'SelB2222',
              url: 'https://example.com/b',
              title: '卡片二',
              version: 1,
              status: 'active',
              created_at: '2026-11-28T07:00:00Z',
              clicks: 5,
              clicks_today: 2,
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const { Route, Routes } = await import('react-router');
    renderWithOrg(
      <Routes>
        <Route path="/orgs/:orgId/links" element={<LinksPage />} />
        <Route
          path="/orgs/:orgId/links/:code"
          element={<div data-testid="detail-route">detail ok</div>}
        />
      </Routes>,
      { orgId: 10, role: 'owner', route: routes.orgLinks(10) },
    );

    expect(await screen.findByText('卡片一')).toBeInTheDocument();

    await user.click(screen.getByRole('checkbox', { name: '选择短链 SelA1111' }));
    expect(screen.getByRole('region', { name: '批量操作栏' })).toHaveTextContent('已选 1 条');

    // 批量选择态下点击第二张卡片标题区应切换勾选，不跳往详情页
    await user.click(screen.getByText('卡片二'));
    expect(screen.queryByTestId('detail-route')).not.toBeInTheDocument();
    expect(screen.getByRole('region', { name: '批量操作栏' })).toHaveTextContent('已选 2 条');
    expect(screen.getByRole('checkbox', { name: '选择短链 SelB2222' })).toHaveAttribute(
      'aria-checked',
      'true',
    );

    // 按 Escape 退出批量态后，点击卡片恢复跳转详情页
    await user.keyboard('{Escape}');
    expect(screen.queryByRole('region', { name: '批量操作栏' })).not.toBeInTheDocument();
    expect(screen.getByRole('checkbox', { name: '选择短链 SelA1111' })).toHaveAttribute(
      'aria-checked',
      'false',
    );

    await user.click(screen.getByText('卡片二'));
    expect(await screen.findByTestId('detail-route')).toBeInTheDocument();
  });

  it('supports Shift+Click range selection across loaded links', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({
          items: [
            {
              code: 'Rng11111',
              url: 'https://example.com/1',
              version: 1,
              status: 'active',
              created_at: '2026-11-28T08:00:00Z',
              clicks: 0,
              clicks_today: 0,
            },
            {
              code: 'Rng22222',
              url: 'https://example.com/2',
              version: 1,
              status: 'active',
              created_at: '2026-11-28T07:00:00Z',
              clicks: 0,
              clicks_today: 0,
            },
            {
              code: 'Rng33333',
              url: 'https://example.com/3',
              version: 1,
              status: 'active',
              created_at: '2026-11-28T06:00:00Z',
              clicks: 0,
              clicks_today: 0,
            },
            {
              code: 'Rng44444',
              url: 'https://example.com/4',
              version: 1,
              status: 'active',
              created_at: '2026-11-28T05:00:00Z',
              clicks: 0,
              clicks_today: 0,
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, { orgId: 11, role: 'owner' });
    expect(await screen.findByText('/r/Rng11111')).toBeInTheDocument();

    await user.click(screen.getByRole('checkbox', { name: '选择短链 Rng11111' }));
    await user.keyboard('{Shift>}');
    await user.click(screen.getByRole('checkbox', { name: '选择短链 Rng33333' }));
    await user.keyboard('{/Shift}');

    expect(screen.getByRole('region', { name: '批量操作栏' })).toHaveTextContent('已选 3 条');
    expect(screen.getByRole('checkbox', { name: '选择短链 Rng11111' })).toHaveAttribute(
      'aria-checked',
      'true',
    );
    expect(screen.getByRole('checkbox', { name: '选择短链 Rng22222' })).toHaveAttribute(
      'aria-checked',
      'true',
    );
    expect(screen.getByRole('checkbox', { name: '选择短链 Rng33333' })).toHaveAttribute(
      'aria-checked',
      'true',
    );
    expect(screen.getByRole('checkbox', { name: '选择短链 Rng44444' })).toHaveAttribute(
      'aria-checked',
      'false',
    );
  });

  it('provides unified 标签 bulk menu for adding and removing tags', async () => {
    const user = userEvent.setup();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload());
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({
          items: [{ id: 10, name: '活动', color: 'yellow' }],
        });
      }
      if (url === '/api/v1/links/bulk' && init?.method === 'POST') {
        const body = JSON.parse(String(init.body)) as {
          action: string;
          codes: string[];
          tag_ids?: number[];
        };
        return jsonResponse({
          action: body.action,
          requested: body.codes.length,
          succeeded_count: body.codes.length,
          failed_count: 0,
          succeeded_codes: body.codes,
          failed: [],
        });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({
          items: [
            {
              code: 'Tag11111',
              url: 'https://example.com/tag',
              version: 1,
              status: 'active',
              created_at: '2026-11-28T08:00:00Z',
              clicks: 0,
              clicks_today: 0,
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, { orgId: 12, role: 'owner' });
    expect(await screen.findByText('/r/Tag11111')).toBeInTheDocument();

    await user.click(screen.getByRole('checkbox', { name: '选择短链 Tag11111' }));
    const bar = screen.getByRole('region', { name: '批量操作栏' });
    await user.click(within(bar).getByRole('button', { name: '标签' }));

    expect(await screen.findByText('添加标签')).toBeInTheDocument();
    expect(screen.getByText('移除标签')).toBeInTheDocument();
    await user.click(screen.getByRole('menuitem', { name: '添加标签 活动' }));

    await waitFor(() => {
      const addCall = fetchSpy.mock.calls.find(
        ([u, init]) =>
          String(u) === '/api/v1/links/bulk' &&
          JSON.parse(String(init?.body)).action === 'add_tags',
      );
      expect(addCall).toBeDefined();
      expect(JSON.parse(String(addCall?.[1]?.body))).toEqual({
        action: 'add_tags',
        codes: ['Tag11111'],
        domain_id: 0,
        tag_ids: [10],
      });
    });

    // 批量成功后自动退出选择态；再次点选邮票并测试移除标签
    expect(screen.queryByRole('region', { name: '批量操作栏' })).not.toBeInTheDocument();
    await user.click(screen.getByRole('checkbox', { name: '选择短链 Tag11111' }));
    const barAgain = screen.getByRole('region', { name: '批量操作栏' });
    await user.click(within(barAgain).getByRole('button', { name: '标签' }));
    await user.click(await screen.findByRole('menuitem', { name: '移除标签 活动' }));

    await waitFor(() => {
      const removeCall = fetchSpy.mock.calls.find(
        ([u, init]) =>
          String(u) === '/api/v1/links/bulk' &&
          JSON.parse(String(init?.body)).action === 'remove_tags',
      );
      expect(removeCall).toBeDefined();
      expect(JSON.parse(String(removeCall?.[1]?.body))).toEqual({
        action: 'remove_tags',
        codes: ['Tag11111'],
        domain_id: 0,
        tag_ids: [10],
      });
    });
  });

  it('displays unique_visitors on link cards and supports sorting by unique_visitors', async () => {
    const user = userEvent.setup();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload({ analytics: true }));
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({
          items: [
            {
              code: 'UvSort01',
              url: 'https://example.com/uv-sort',
              title: '访客测试链接',
              status: 'active',
              created_at: '2026-11-28T08:00:00Z',
              clicks: 120,
              clicks_today: 8,
              unique_visitors: 47,
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, { orgId: 1, role: 'owner' });
    expect(await screen.findByText('/r/UvSort01')).toBeInTheDocument();
    expect(screen.getByText('47')).toBeInTheDocument();
    expect(screen.getByText('访客')).toBeInTheDocument();

    await user.click(screen.getByRole('combobox', { name: '排序方式' }));
    await user.click(await screen.findByRole('option', { name: '按访客数' }));

    await waitFor(() => {
      expect(
        fetchSpy.mock.calls.some(
          ([u]) =>
            String(u).includes('/api/v1/links') && String(u).includes('sort=unique_visitors'),
        ),
      ).toBe(true);
    });
  });

  it('navigates to link history tab when analytics is disabled for audit-authorized roles, and hides it for viewer', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse(capabilitiesPayload({ analytics: false }));
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({
          items: [
            {
              code: 'Hist0001',
              url: 'https://example.com/hist',
              status: 'active',
              created_at: '2026-11-28T08:00:00Z',
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    function DetailProbe() {
      const loc = useLocation();
      return <div data-testid="detail-route">{loc.pathname + loc.search}</div>;
    }

    const { unmount } = renderWithOrg(
      <Routes>
        <Route path="/orgs/:orgId/links" element={<LinksPage />} />
        <Route path="/orgs/:orgId/links/:code" element={<DetailProbe />} />
      </Routes>,
      {
        orgId: 1,
        role: 'owner',
        route: '/orgs/1/links',
      },
    );

    expect(await screen.findByText('/r/Hist0001')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '操作 Hist0001' }));
    await user.click(await screen.findByRole('menuitem', { name: /查看操作历史/ }));
    expect(await screen.findByTestId('detail-route')).toHaveTextContent(
      '/orgs/1/links/Hist0001?tab=history',
    );
    unmount();

    renderWithOrg(<LinksPage />, { orgId: 1, role: 'viewer', route: '/orgs/1/links' });
    expect(await screen.findByText('/r/Hist0001')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '操作 Hist0001' }));
    expect(await screen.findByRole('menuitem', { name: /查看二维码/ })).toBeInTheDocument();
    expect(screen.queryByRole('menuitem', { name: /查看操作历史/ })).not.toBeInTheDocument();
  });

  it('displays brand domain links, supports domain_id filter, and disambiguates duplicate codes on navigation', async () => {
    const user = userEvent.setup();
    const linkFetchUrls: string[] = [];

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          ...capabilitiesPayload(),
          features: {
            analytics: true,
            webhooks: true,
            risk_scan: true,
            email: false,
            domains: true,
          },
        });
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url === '/api/v1/domains') {
        return jsonResponse({
          items: [
            {
              id: 5,
              host: 'go.acme.com',
              status: 'verified',
              txt_record_host: '_ori-verify.go.acme.com',
              verification_token: 'tok-5',
              active_link_count: 1,
              created_at: '2026-12-03T08:00:00Z',
              updated_at: '2026-12-03T08:00:00Z',
            },
          ],
        });
      }
      if (url.startsWith('/api/v1/links')) {
        linkFetchUrls.push(url);
        return jsonResponse({
          items: [
            {
              code: 'promo',
              domain_id: 5,
              domain_host: 'go.acme.com',
              short_path: '/promo',
              url: 'https://acme.example/promo-custom',
              status: 'active',
              created_at: '2026-12-03T09:00:00Z',
              clicks: 12,
              clicks_today: 2,
            },
            {
              code: 'promo',
              short_path: '/r/promo',
              url: 'https://acme.example/promo-default',
              status: 'active',
              created_at: '2026-12-03T08:00:00Z',
              clicks: 3,
              clicks_today: 0,
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    function DetailProbe() {
      const loc = useLocation();
      return <div data-testid="detail-route">{loc.pathname + loc.search}</div>;
    }

    renderWithOrg(
      <Routes>
        <Route path="/orgs/:orgId/links" element={<LinksPage />} />
        <Route path="/orgs/:orgId/links/:code" element={<DetailProbe />} />
      </Routes>,
      { orgId: 1, role: 'owner', route: '/orgs/1/links' },
    );

    const customAnchor = await screen.findByRole('link', { name: /go\.acme\.com\/promo/ });
    expect(customAnchor).toHaveAttribute('href', 'https://go.acme.com/promo');
    expect(screen.getByRole('link', { name: /\/r\/promo/ })).toBeInTheDocument();

    // Filter by custom domain via Select
    await user.click(await screen.findByRole('combobox', { name: '按域名筛选' }));
    await user.click(await screen.findByRole('option', { name: 'go.acme.com' }));
    await waitFor(() => {
      expect(linkFetchUrls.some((u) => u.includes('domain_id=5'))).toBe(true);
    });

    // Clicking duplicate code stats disambiguates with domain_id
    const clickBadges = screen.getAllByRole('link', { name: /次点击/ });
    await user.click(clickBadges[1]!);
    expect(await screen.findByTestId('detail-route')).toHaveTextContent(
      '/orgs/1/links/promo?domain_id=0',
    );
  });

  it('sends domain_id=0 for non-duplicate default-domain links when domainsEnabled is true and invalidates domains cache after mutation', async () => {
    const user = userEvent.setup();
    let domainFetches = 0;
    const mutationUrls: Array<{ method: string; url: string }> = [];

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          ...capabilitiesPayload(),
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: false,
            email: false,
            domains: true,
          },
        });
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url === '/api/v1/domains') {
        domainFetches += 1;
        return jsonResponse({
          items: [
            {
              id: 5,
              host: 'go.acme.com',
              status: 'verified',
              txt_record_host: '_ori-verify.go.acme.com',
              verification_token: 'tok-5',
              active_link_count: 1,
              created_at: '2026-12-03T08:00:00Z',
              updated_at: '2026-12-03T08:00:00Z',
            },
          ],
        });
      }
      if (url === '/api/v1/links/promo?domain_id=0' && method === 'PATCH') {
        mutationUrls.push({ method, url });
        return jsonResponse({
          code: 'promo',
          url: 'https://acme.example/promo-default',
          title: '已编辑标题',
          version: 2,
          status: 'active',
          created_at: '2026-12-03T08:00:00Z',
        });
      }
      if (url.startsWith('/api/v1/links')) {
        // 模拟仅加载到默认域这一条（同名自定义域短链在下一页或被 domain_id=0 过滤掉）。
        return jsonResponse({
          items: [
            {
              code: 'promo',
              short_path: '/r/promo',
              url: 'https://acme.example/promo-default',
              title: '原标题',
              version: 1,
              status: 'active',
              created_at: '2026-12-03T08:00:00Z',
              clicks: 3,
              clicks_today: 0,
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });

    renderWithOrg(<LinksPage />, {
      orgId: 1,
      role: 'owner',
      route: '/orgs/1/links?domain_id=0',
    });

    const statsLink = await screen.findByRole('link', { name: /3.*次点击/ });
    expect(statsLink).toHaveAttribute('href', '/orgs/1/links/promo?domain_id=0');

    await waitFor(() => {
      expect(domainFetches).toBeGreaterThanOrEqual(1);
    });
    const domainsBeforeEdit = domainFetches;

    await user.click(screen.getByRole('button', { name: '操作 promo' }));
    await user.click(await screen.findByRole('menuitem', { name: /编辑目标网址/ }));
    const titleInput = await screen.findByLabelText('标题 / 备注（可选）');
    await user.clear(titleInput);
    await user.type(titleInput, '已编辑标题');
    await user.click(screen.getByRole('button', { name: '保存修改' }));

    await waitFor(() => {
      expect(mutationUrls).toEqual([{ method: 'PATCH', url: '/api/v1/links/promo?domain_id=0' }]);
    });
    await waitFor(() => {
      expect(domainFetches).toBeGreaterThan(domainsBeforeEdit);
    });
  });

  it('keys bulk selection by composite (domain_id, code), groups bulk requests by domain, and displays domain-qualified failures', async () => {
    const user = userEvent.setup();
    const consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => undefined);
    const toastSpy = vi.spyOn(toast, 'success');
    const bulkRequests: Array<{ action: string; codes: string[]; domain_id?: number }> = [];

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          ...capabilitiesPayload(),
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: false,
            email: false,
            domains: true,
          },
        });
      }
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url === '/api/v1/domains') {
        return jsonResponse({
          items: [
            {
              id: 5,
              host: 'go.acme.com',
              status: 'verified',
              txt_record_host: '_ori-verify.go.acme.com',
              verification_token: 'tok-5',
              active_link_count: 1,
              created_at: '2026-12-03T08:00:00Z',
              updated_at: '2026-12-03T08:00:00Z',
            },
          ],
        });
      }
      if (url === '/api/v1/links/bulk' && init?.method === 'POST') {
        const body = JSON.parse(String(init.body)) as {
          action: string;
          codes: string[];
          domain_id?: number;
        };
        bulkRequests.push(body);
        if (body.action === 'disable' && body.domain_id === 5) {
          return jsonResponse({
            action: 'disable',
            requested: 1,
            succeeded_count: 0,
            failed_count: 1,
            succeeded_codes: [],
            failed: [{ code: 'promo', error_code: 'LINK_BANNED', message: 'banned' }],
          });
        }
        if (body.action === 'delete') {
          return jsonResponse({
            action: 'delete',
            requested: 1,
            succeeded_count: 0,
            failed_count: 1,
            succeeded_codes: [],
            failed: [{ code: 'promo', error_code: 'LINK_BANNED', message: 'banned' }],
          });
        }
        return jsonResponse({
          action: body.action,
          requested: body.codes.length,
          succeeded_count: body.codes.length,
          failed_count: 0,
          succeeded_codes: body.codes,
          failed: [],
        });
      }
      if (url.includes('trashed=1')) {
        return jsonResponse({
          items: [
            {
              code: 'promo',
              domain_id: 5,
              domain_host: 'go.acme.com',
              url: 'https://acme.example/custom-trash',
              status: 'active',
              deleted_at: '2026-12-03T10:00:00Z',
              created_at: '2026-12-03T09:00:00Z',
            },
            {
              code: 'promo',
              url: 'https://acme.example/default-trash',
              status: 'active',
              deleted_at: '2026-12-03T10:00:00Z',
              created_at: '2026-12-03T08:00:00Z',
            },
          ],
        });
      }
      if (url.startsWith('/api/v1/links')) {
        return jsonResponse({
          items: [
            {
              code: 'promo',
              domain_id: 5,
              domain_host: 'go.acme.com',
              short_path: '/promo',
              url: 'https://acme.example/promo-custom',
              status: 'banned',
              ban_reason: 'phishing',
              created_at: '2026-12-03T09:00:00Z',
              clicks: 12,
              clicks_today: 2,
            },
            {
              code: 'promo',
              short_path: '/r/promo',
              url: 'https://acme.example/promo-default',
              status: 'active',
              created_at: '2026-12-03T08:00:00Z',
              clicks: 3,
              clicks_today: 0,
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<LinksPage />, { orgId: 1, role: 'owner' });

    const customCheckbox = await screen.findByRole('checkbox', {
      name: '选择短链 go.acme.com/promo',
    });
    const defaultCheckbox = screen.getByRole('checkbox', { name: '选择短链 promo' });

    // 勾选自定义域名 promo 不得连带勾选平台默认域名的 promo。
    await user.click(customCheckbox);
    expect(customCheckbox).toHaveAttribute('aria-checked', 'true');
    expect(defaultCheckbox).toHaveAttribute('aria-checked', 'false');
    const bar = screen.getByRole('region', { name: '批量操作栏' });
    expect(bar).toHaveTextContent('已选 1 条');

    // 全选已加载后应精确选中 2 条（无重复），并按 domain_id 分桶发起两次请求。
    await user.click(within(bar).getByRole('button', { name: '全选已加载' }));
    expect(bar).toHaveTextContent('已选 2 条');
    expect(defaultCheckbox).toHaveAttribute('aria-checked', 'true');

    await user.click(within(bar).getByRole('button', { name: '停用' }));

    const banner = await screen.findByRole('alert');
    expect(banner).toHaveTextContent('批量停用部分完成：成功 1 条，失败 1 条');
    expect(banner).toHaveTextContent('go.acme.com/promo');
    expect(bulkRequests.slice(0, 2)).toEqual([
      { action: 'disable', codes: ['promo'], domain_id: 5 },
      { action: 'disable', codes: ['promo'], domain_id: 0 },
    ]);

    // 仅保留失败的自定义域名条目在选区中；撤销只撤销成功项（domain_id=0）。
    expect(customCheckbox).toHaveAttribute('aria-checked', 'true');
    expect(defaultCheckbox).toHaveAttribute('aria-checked', 'false');

    const bulkToast = toastSpy.mock.calls.find(
      ([msg]) => typeof msg === 'string' && msg.includes('批量停用完成'),
    );
    const toastOpts = bulkToast?.[1] as { action?: { label?: string; onClick?: () => void } };
    act(() => {
      toastOpts?.action?.onClick?.();
    });

    await waitFor(() => {
      expect(bulkRequests).toHaveLength(3);
      expect(screen.queryByRole('region', { name: '批量操作栏' })).not.toBeInTheDocument();
    });
    expect(bulkRequests[2]).toEqual({ action: 'enable', codes: ['promo'], domain_id: 0 });

    // 同短码跨域名双双失败时，错误横幅以复合键渲染，无重复 key 警告且展示各自域名。
    await user.click(customCheckbox);
    await user.click(defaultCheckbox);
    const deleteBar = screen.getByRole('region', { name: '批量操作栏' });
    await user.click(within(deleteBar).getByRole('button', { name: '移入回收站' }));
    const bothFailedBanner = await screen.findByRole('alert');
    expect(bothFailedBanner).toHaveTextContent('批量移入回收站部分完成：成功 0 条，失败 2 条');
    expect(bothFailedBanner).toHaveTextContent('go.acme.com/promo');
    expect(bothFailedBanner).toHaveTextContent('/r/promo');
    expect(
      consoleErrorSpy.mock.calls.some((args) =>
        args.some((arg) => typeof arg === 'string' && arg.includes('same key')),
      ),
    ).toBe(false);

    // 回收站全选同名跨域名短链：确认弹窗计数精确为 2 条且分桶彻底删除。
    await user.click(screen.getByRole('button', { name: '回收站' }));
    expect(await screen.findByText('go.acme.com/promo')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '更多操作' }));
    await user.click(await screen.findByRole('menuitem', { name: '批量选择' }));
    const trashBar = await screen.findByRole('region', { name: '批量操作栏' });
    await user.click(within(trashBar).getByRole('button', { name: '全选已加载' }));
    await user.click(within(trashBar).getByRole('button', { name: '彻底删除' }));
    const confirmDialog = await screen.findByRole('alertdialog');
    expect(confirmDialog).toHaveTextContent('彻底删除选中的 2 条短链？');
    await user.click(screen.getByRole('button', { name: '确认彻底删除' }));

    await waitFor(() => {
      expect(bulkRequests.slice(5)).toEqual([
        { action: 'permanent_delete', codes: ['promo'], domain_id: 5 },
        { action: 'permanent_delete', codes: ['promo'], domain_id: 0 },
      ]);
    });
  });
});
