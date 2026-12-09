import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Link, Route, Routes, useLocation } from 'react-router';
import { toast } from 'sonner';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { Role } from '@/features/auth/api';
import { ROUTE_PATTERNS, routes } from '@/app/routes';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import { LinkStatsPage } from './LinkStatsPage';

function renderStatsPage(orgId = 1, code = 'AbC12345', role: Role = 'owner', query = '') {
  return renderWithOrg(
    <Routes>
      <Route path={ROUTE_PATTERNS.orgLinkStats} element={<LinkStatsPage />} />
    </Routes>,
    { orgId, role, route: `${routes.linkStats(orgId, code)}${query}` },
  );
}

describe('LinkStatsPage', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('shows disabled notice and does not fetch stats when analytics is disabled', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: false, webhooks: true, risk_scan: true, email: false },
        });
      }
      if (url === '/api/v1/links/AbC12345') {
        return jsonResponse({
          code: 'AbC12345',
          url: 'https://example.com/landing',
          status: 'active',
          created_at: '2026-11-25T08:00:00Z',
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderStatsPage(1, 'AbC12345');

    expect(await screen.findByText('访问统计暂未开启')).toBeInTheDocument();
    expect(fetchSpy.mock.calls.some(([input]) => String(input).includes('/stats'))).toBe(false);
  });

  it('recovers capabilities error, localizes breakdown labels, supports 90d range and in-page disable', async () => {
    const user = userEvent.setup();
    let failCapabilities = true;
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        if (failCapabilities) {
          return jsonResponse({ code: 'PROVIDER_UNAVAILABLE', message: 'bad gateway' }, 502);
        }
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: true, risk_scan: true, email: false },
        });
      }
      if (url === '/api/v1/links/AbC12345' && init?.method === 'PATCH') {
        return jsonResponse({
          code: 'AbC12345',
          url: 'https://example.com/landing',
          status: 'disabled',
          created_at: '2026-11-25T08:00:00Z',
        });
      }
      if (url === '/api/v1/links/AbC12345') {
        return jsonResponse({
          code: 'AbC12345',
          url: 'https://example.com/landing',
          status: 'active',
          created_at: '2026-11-25T08:00:00Z',
          last_clicked_at: '2026-11-25T10:30:00Z',
          clicks: 18,
          clicks_today: 4,
        });
      }
      if (url.startsWith('/api/v1/links/AbC12345/stats')) {
        const parsed = new URL(url, 'http://localhost');
        if (parsed.searchParams.get('granularity') === 'hour') {
          return jsonResponse({
            code: 'AbC12345',
            granularity: 'hour',
            total_clicks: 18,
            last_clicked_at: '2026-11-25T10:30:00Z',
            range_clicks: 6,
            range_bot_clicks: 1,
            from: '2026-11-24T11:00:00Z',
            to: '2026-11-25T10:00:00Z',
            hourly_clicks: [
              { hour: '2026-11-25T09:00:00Z', clicks: 4, bot_clicks: 1 },
              { hour: '2026-11-25T10:00:00Z', clicks: 2, bot_clicks: 0 },
            ],
            referrers: [{ referrer: 'direct', clicks: 5 }],
            countries: [{ country: 'US', clicks: 5 }],
            devices: [
              { device: 'desktop', clicks: 5 },
              { device: 'bot', clicks: 1 },
            ],
            os: [{ os: 'macos', clicks: 5 }],
            browsers: [{ browser: 'chrome', clicks: 5 }],
            triggers: [{ trigger: 'click', clicks: 5 }],
            daily_visitors: [{ day: '2026-11-25', visitors: 3 }],
            unique_visitors: 3,
          });
        }
        return jsonResponse({
          code: 'AbC12345',
          granularity: 'day',
          total_clicks: 18,
          last_clicked_at: '2026-11-25T10:30:00Z',
          range_clicks: 15,
          range_bot_clicks: 2,
          from: '2026-11-18T00:00:00Z',
          to: '2026-11-25T00:00:00Z',
          clicks: [{ day: '2026-11-25', clicks: 4, bot_clicks: 2 }],
          referrers: [{ referrer: 'direct', clicks: 10 }],
          countries: [
            { country: 'US', clicks: 7 },
            { country: 'unknown', clicks: 3 },
          ],
          devices: [
            { device: 'desktop', clicks: 10 },
            { device: 'bot', clicks: 2 },
            { device: 'mobile', clicks: 0 },
          ],
          os: [
            { os: 'macos', clicks: 6 },
            { os: 'ios', clicks: 4 },
          ],
          browsers: [
            { browser: 'wechat', clicks: 5 },
            { browser: 'chrome', clicks: 5 },
          ],
          triggers: [
            { trigger: 'click', clicks: 7 },
            { trigger: 'qr', clicks: 3 },
          ],
          daily_visitors: [{ day: '2026-11-25', visitors: 3 }],
          unique_visitors: 9,
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderStatsPage(1, 'AbC12345');

    expect(await screen.findByText(/功能状态加载失败/)).toBeInTheDocument();
    expect(fetchSpy.mock.calls.some(([input]) => String(input).includes('/stats'))).toBe(false);

    failCapabilities = false;
    await user.click(screen.getByRole('button', { name: '重试' }));
    expect(await screen.findByText('历史总点击')).toBeInTheDocument();
    expect(screen.getByText(/最近访问/)).toBeInTheDocument();
    expect(screen.getByText('18')).toBeInTheDocument();
    expect(screen.getByText('15')).toBeInTheDocument();
    expect(screen.getByText('含 2 次爬虫访问')).toBeInTheDocument();
    expect(screen.getByText('直接访问')).toBeInTheDocument();
    expect(screen.getByText('美国 (US)')).toBeInTheDocument();
    expect(screen.getByText('未知地区')).toBeInTheDocument();
    expect(screen.getByText('桌面端')).toBeInTheDocument();
    expect(screen.getByText('爬虫')).toBeInTheDocument();
    expect(screen.queryByText('移动端')).not.toBeInTheDocument();

    // 切换“隐藏爬虫”开关：实时扣除 bot_clicks 并隐藏爬虫设备行。
    const botSwitch = screen.getByRole('switch', { name: '隐藏爬虫' });
    await user.click(botSwitch);
    expect(screen.getByText('13')).toBeInTheDocument();
    expect(screen.getByText('已过滤 2 次爬虫访问')).toBeInTheDocument();
    expect(screen.queryByText('爬虫')).not.toBeInTheDocument();

    // 切换访问环境 4 个维度 Tab：系统 / 浏览器 / 访问方式。
    await user.click(screen.getByRole('button', { name: '系统' }));
    expect(screen.getByText('macOS')).toBeInTheDocument();
    expect(screen.getByText('iOS')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '浏览器' }));
    expect(screen.getByText('微信内浏览')).toBeInTheDocument();
    expect(screen.getByText('Chrome')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '访问方式' }));
    expect(screen.getAllByText('直接访问')).toHaveLength(2);
    expect(screen.getByText('二维码扫码')).toBeInTheDocument();
    expect(screen.getByRole('img', { name: /直接访问.*二维码扫码/ })).toBeInTheDocument();

    // 切换到 24 小时视图：请求 granularity=hour，在趋势说明 Tooltip 中保留口径并隐藏 UV 切换。
    await user.click(screen.getByRole('button', { name: '24 小时' }));
    await waitFor(() => {
      expect(
        fetchSpy.mock.calls.some(([input]) => String(input).includes('granularity=hour')),
      ).toBe(true);
    });
    expect(await screen.findByRole('button', { name: '趋势统计口径说明' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '双线对比' })).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '近 90 天' }));
    await waitFor(() => {
      const statsCalls = fetchSpy.mock.calls.filter(([input]) => String(input).includes('/stats'));
      expect(statsCalls.length).toBeGreaterThanOrEqual(3);
    });

    await user.click(screen.getByRole('button', { name: '停用' }));
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links/AbC12345',
        expect.objectContaining({
          method: 'PATCH',
          body: JSON.stringify({ disabled: true }),
        }),
      );
    });
  });

  it.each([true, false])(
    'shows empty not-found state without Copy/QR/Visit actions on 404 detail (analytics=%s)',
    async (analyticsEnabled) => {
      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
        const url = String(input);
        if (url === '/api/v1/capabilities') {
          return jsonResponse({
            auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
            features: {
              analytics: analyticsEnabled,
              webhooks: true,
              risk_scan: true,
              email: false,
            },
          });
        }
        if (url === '/api/v1/links/AbC12345') {
          return jsonResponse({ code: 'LINK_NOT_FOUND', message: 'link not found' }, 404);
        }
        if (url.startsWith('/api/v1/links/AbC12345/stats')) {
          return jsonResponse({ code: 'LINK_NOT_FOUND', message: 'link not found' }, 404);
        }
        throw new Error(`unexpected fetch: ${url}`);
      });

      renderStatsPage(1, 'AbC12345');

      expect(await screen.findByText('短链不存在或已被删除')).toBeInTheDocument();
      expect(screen.queryByRole('button', { name: '复制短链' })).not.toBeInTheDocument();
      expect(screen.queryByRole('button', { name: /二维码/ })).not.toBeInTheDocument();
      expect(screen.queryByRole('link', { name: /访问/ })).not.toBeInTheDocument();
      await waitFor(() => {
        expect(fetchSpy.mock.calls.some(([input]) => String(input).includes('/stats'))).toBe(false);
      });
    },
  );

  it('shows retryable ErrorAlert on 500 detail error and refetches both detail and stats on Refresh', async () => {
    const user = userEvent.setup();
    let failDetail = true;
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: true, risk_scan: true, email: false },
        });
      }
      if (url === '/api/v1/links/AbC12345') {
        if (failDetail) {
          return jsonResponse({ code: 'INTERNAL_ERROR', message: 'internal error' }, 500);
        }
        return jsonResponse({
          code: 'AbC12345',
          url: 'https://example.com/landing',
          status: 'active',
          created_at: '2026-11-25T08:00:00Z',
          clicks: 18,
          clicks_today: 4,
        });
      }
      if (url.startsWith('/api/v1/links/AbC12345/stats')) {
        return jsonResponse({
          code: 'AbC12345',
          granularity: 'day',
          total_clicks: 18,
          range_clicks: 12,
          range_bot_clicks: 0,
          from: '2026-11-18T00:00:00Z',
          to: '2026-11-25T00:00:00Z',
          clicks: [{ day: '2026-11-25', clicks: 4, bot_clicks: 0 }],
          referrers: [],
          countries: [],
          devices: [],
          os: [],
          browsers: [],
          triggers: [],
          daily_visitors: [{ day: '2026-11-25', visitors: 3 }],
          unique_visitors: 9,
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderStatsPage(1, 'AbC12345');

    expect(await screen.findByText(/加载短链详情失败/)).toBeInTheDocument();

    failDetail = false;
    await user.click(screen.getByRole('button', { name: '重试' }));
    expect(await screen.findByText('https://example.com/landing')).toBeInTheDocument();

    const detailCountBefore = fetchSpy.mock.calls.filter(
      ([input]) => String(input) === '/api/v1/links/AbC12345',
    ).length;
    const statsCountBefore = fetchSpy.mock.calls.filter(([input]) =>
      String(input).includes('/stats'),
    ).length;

    await user.click(screen.getByRole('button', { name: '刷新统计' }));

    await waitFor(() => {
      const detailCountAfter = fetchSpy.mock.calls.filter(
        ([input]) => String(input) === '/api/v1/links/AbC12345',
      ).length;
      const statsCountAfter = fetchSpy.mock.calls.filter(([input]) =>
        String(input).includes('/stats'),
      ).length;
      expect(detailCountAfter).toBeGreaterThan(detailCountBefore);
      expect(statsCountAfter).toBeGreaterThan(statsCountBefore);
    });
  });

  it('loads link history tab for owner, supports 90d window, links to audit page, and invalidates after disable', async () => {
    const user = userEvent.setup();
    let auditCallCount = 0;

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const parsed = new URL(String(input), 'http://localhost');
      if (parsed.pathname === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: false, webhooks: false, risk_scan: true, email: false },
        });
      }
      if (parsed.pathname === '/api/v1/links/AbC12345' && init?.method === 'PATCH') {
        return jsonResponse({
          code: 'AbC12345',
          url: 'https://v2.example.com',
          status: 'disabled',
          version: 2,
          created_at: '2026-11-25T08:00:00Z',
        });
      }
      if (parsed.pathname === '/api/v1/links/AbC12345') {
        return jsonResponse({
          code: 'AbC12345',
          url: 'https://v2.example.com',
          status: 'active',
          version: 1,
          created_at: '2026-11-25T08:00:00Z',
        });
      }
      if (parsed.pathname === '/api/v1/audit-logs') {
        auditCallCount += 1;
        return jsonResponse({
          items: [
            {
              id: 31,
              actor_kind: 'user',
              actor_id: 7,
              actor_email: 'alice@example.com',
              actor_name: 'Alice',
              action: 'link.update',
              target_type: 'link',
              target_id: 'AbC12345',
              request_id: 'req-hist-31',
              metadata: {
                fields: ['url'],
                previous_url: 'https://v1.example.com',
                url: 'https://v2.example.com',
              },
              created_at: '2026-11-25T09:00:00Z',
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderStatsPage(1, 'AbC12345', 'owner');

    await user.click(await screen.findByRole('tab', { name: '操作历史' }));

    expect(await screen.findByText(/目标地址变更/)).toBeInTheDocument();
    expect(screen.getByText('https://v1.example.com → https://v2.example.com')).toBeInTheDocument();
    expect(
      fetchSpy.mock.calls.some(([input]) => {
        const params = new URL(String(input), 'http://localhost').searchParams;
        return params.get('target_type') === 'link' && params.get('target_id') === 'AbC12345';
      }),
    ).toBe(true);

    const fullAuditLink = screen.getByRole('link', { name: /在审计日志中查看/ });
    expect(fullAuditLink).toHaveAttribute(
      'href',
      '/orgs/1/audit-logs?target_type=link&target_id=AbC12345',
    );

    const beforeSwitchCount = auditCallCount;
    await user.click(screen.getByRole('button', { name: '近 90 天' }));
    await waitFor(() => expect(auditCallCount).toBeGreaterThan(beforeSwitchCount));
    expect(fullAuditLink).toHaveAttribute(
      'href',
      '/orgs/1/audit-logs?target_type=link&target_id=AbC12345&range=90d',
    );

    // 站内停用触发 auditKeys 缓存失效与重新拉取。
    const beforeDisableCount = auditCallCount;
    await user.click(screen.getByRole('button', { name: '停用' }));
    await waitFor(() => expect(auditCallCount).toBeGreaterThan(beforeDisableCount));
  });

  it('blocks 操作历史 tab API calls for member role', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: false, webhooks: false, risk_scan: true, email: false },
        });
      }
      if (url === '/api/v1/links/AbC12345') {
        return jsonResponse({
          code: 'AbC12345',
          url: 'https://v2.example.com',
          status: 'active',
          created_at: '2026-11-25T08:00:00Z',
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderStatsPage(1, 'AbC12345', 'member', '?tab=history');

    expect(await screen.findByText('仅所有者与管理员可查看操作历史')).toBeInTheDocument();
    expect(
      fetchSpy.mock.calls.some(([input]) => String(input).includes('/api/v1/audit-logs')),
    ).toBe(false);
  });

  it('shows dynamic back link label from overview/audit and exposes Undo action on soft delete', async () => {
    const user = userEvent.setup();
    const toastSuccessSpy = vi.spyOn(toast, 'success');

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [],
          features: { analytics: false, webhooks: false, risk_scan: false, email: false },
        });
      }
      if (url === '/api/v1/links/AbC12345' && init?.method === 'DELETE') {
        return jsonResponse(null, 204);
      }
      if (url === '/api/v1/links/AbC12345/restore' && init?.method === 'POST') {
        return jsonResponse({
          code: 'AbC12345',
          url: 'https://v2.example.com',
          status: 'active',
          created_at: '2026-11-25T08:00:00Z',
        });
      }
      if (url === '/api/v1/links/AbC12345') {
        return jsonResponse({
          code: 'AbC12345',
          url: 'https://v2.example.com',
          status: 'active',
          created_at: '2026-11-25T08:00:00Z',
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(
      <Routes>
        <Route
          path="/start"
          element={
            <Link
              to={routes.linkStats(1, 'AbC12345')}
              state={{ from: '/orgs/1/overview?range=30d' }}
            >
              open stats
            </Link>
          }
        />
        <Route path={ROUTE_PATTERNS.orgLinkStats} element={<LinkStatsPage />} />
        <Route path="/orgs/:orgId/overview" element={<div>overview destination</div>} />
      </Routes>,
      {
        orgId: 1,
        role: 'owner',
        route: '/start',
      },
    );

    await user.click(screen.getByRole('link', { name: 'open stats' }));

    const backLink = await screen.findByRole('link', { name: /返回数据概览/ });
    expect(backLink).toHaveAttribute('href', '/orgs/1/overview?range=30d');

    // 软删除直接移入回收站并跳回来源页，通过 Toast「撤销」可逆恢复（与列表页一致）。
    await user.click(await screen.findByRole('button', { name: '移入回收站' }));

    expect(await screen.findByText('overview destination')).toBeInTheDocument();
    const deleteToastCall = toastSuccessSpy.mock.calls.find(
      ([msg]) => typeof msg === 'string' && msg.includes('/r/AbC12345'),
    );
    expect(deleteToastCall).toBeDefined();
    const toastOpts = deleteToastCall?.[1] as
      { action?: { label?: string; onClick?: () => void } } | undefined;
    expect(toastOpts?.action?.label).toBe('撤销');
    toastOpts?.action?.onClick?.();

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/links/AbC12345/restore',
        expect.objectContaining({ method: 'POST' }),
      );
    });
    expect(toastSuccessSpy).toHaveBeenCalledWith('已撤销删除，/r/AbC12345 已恢复');
  });

  it('supports custom UTC date range (multi-day and single-day), validates bounds without firing bad requests, and clears params on preset switch', async () => {
    const user = userEvent.setup();
    const statsRequests: string[] = [];

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: true, risk_scan: true, email: false },
        });
      }
      if (url === '/api/v1/links/AbC12345') {
        return jsonResponse({
          code: 'AbC12345',
          url: 'https://example.com/promo',
          status: 'active',
          created_at: '2026-10-01T08:00:00Z',
        });
      }
      if (url.startsWith('/api/v1/links/AbC12345/stats')) {
        statsRequests.push(url);
        const parsed = new URL(url, 'http://localhost');
        const from = parsed.searchParams.get('from') ?? '2026-11-10T00:00:00Z';
        const to = parsed.searchParams.get('to') ?? '2026-11-12T00:00:00Z';
        const fromDay = from.slice(0, 10);
        const toDay = to.slice(0, 10);
        const singleDay = fromDay === toDay;
        return jsonResponse({
          code: 'AbC12345',
          granularity: 'day',
          total_clicks: 100,
          range_clicks: singleDay ? 9 : 24,
          range_bot_clicks: 0,
          from,
          to,
          clicks: singleDay
            ? [{ day: fromDay, clicks: 9, bot_clicks: 0 }]
            : [
                { day: fromDay, clicks: 10, bot_clicks: 0 },
                { day: toDay, clicks: 14, bot_clicks: 0 },
              ],
          referrers: [{ referrer: 'google.com', clicks: singleDay ? 9 : 24 }],
          countries: [{ country: 'CN', clicks: singleDay ? 9 : 24 }],
          devices: [{ device: 'mobile', clicks: singleDay ? 9 : 24 }],
          os: [{ os: 'ios', clicks: singleDay ? 9 : 24 }],
          browsers: [{ browser: 'safari', clicks: singleDay ? 9 : 24 }],
          triggers: [{ trigger: 'click', clicks: singleDay ? 9 : 24 }],
          daily_visitors: singleDay
            ? [{ day: fromDay, visitors: 7 }]
            : [
                { day: fromDay, visitors: 8 },
                { day: toDay, visitors: 11 },
              ],
          unique_visitors: singleDay ? 7 : 19,
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    function LocationProbe() {
      const loc = useLocation();
      return <div data-testid="location-probe">{loc.pathname + loc.search}</div>;
    }

    renderWithOrg(
      <Routes>
        <Route
          path={ROUTE_PATTERNS.orgLinkStats}
          element={
            <>
              <LinkStatsPage />
              <LocationProbe />
            </>
          }
        />
      </Routes>,
      {
        orgId: 1,
        role: 'owner',
        route: routes.linkStats(1, 'AbC12345'),
      },
    );

    expect(await screen.findByText('近 7 天点击')).toBeInTheDocument();

    // 切换到「自定义」后自动填默认区间并展示日期选择条。
    await user.click(screen.getByRole('button', { name: '自定义' }));
    const fromInput = await screen.findByLabelText('起始日期');
    const toInput = screen.getByLabelText('结束日期');
    expect(screen.getByTestId('location-probe')).toHaveTextContent(/range=custom&from=.*&to=/);

    // 输入非法区间（起始晚于结束）：提示中文错误且不触发额外请求。
    const callsBeforeInvalid = statsRequests.length;
    await user.clear(fromInput);
    await user.type(fromInput, '2026-11-15');
    await user.clear(toInput);
    await user.type(toInput, '2026-11-10');
    await user.click(screen.getByRole('button', { name: '应用' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('起始日期不能晚于结束日期');
    expect(statsRequests).toHaveLength(callsBeforeInvalid);

    // 输入超 90 天区间：拦截并不发请求。
    await user.clear(fromInput);
    await user.type(fromInput, '2026-07-01');
    await user.clear(toInput);
    await user.type(toInput, '2026-11-15');
    await user.click(screen.getByRole('button', { name: '应用' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('单次查询跨度不能超过 90 天');
    expect(statsRequests).toHaveLength(callsBeforeInvalid);

    // 应用合法多日区间：精确发起 UTC 零点请求并更新 URL 与趋势日期徽章。
    await user.clear(fromInput);
    await user.type(fromInput, '2026-11-10');
    await user.clear(toInput);
    await user.type(toInput, '2026-11-12');
    await user.click(screen.getByRole('button', { name: '应用' }));

    await waitFor(() => {
      expect(statsRequests.at(-1)).toContain(
        'granularity=day&from=2026-11-10T00%3A00%3A00Z&to=2026-11-12T00%3A00%3A00Z',
      );
    });
    expect(screen.getByTestId('location-probe')).toHaveTextContent(
      `${routes.linkStats(1, 'AbC12345')}?range=custom&from=2026-11-10&to=2026-11-12`,
    );
    expect(await screen.findByText('所选区间点击')).toBeInTheDocument();
    expect(screen.getByText('2026-11-10 至 2026-11-12 (UTC)')).toBeInTheDocument();

    // 应用单日区间：支持 from == to，KPI 切换为「所选日期」并渲染单日徽章。
    await user.clear(fromInput);
    await user.type(fromInput, '2026-11-11');
    await user.clear(toInput);
    await user.type(toInput, '2026-11-11');
    await user.click(screen.getByRole('button', { name: '应用' }));

    await waitFor(() => {
      expect(statsRequests.at(-1)).toContain(
        'granularity=day&from=2026-11-11T00%3A00%3A00Z&to=2026-11-11T00%3A00%3A00Z',
      );
    });
    expect(await screen.findByText('所选日期点击')).toBeInTheDocument();
    expect(screen.getByText('2026-11-11 (UTC)')).toBeInTheDocument();

    // 切回默认近 7 天：清理 URL 中的 range/from/to 并隐藏自定义条。
    await user.click(screen.getByRole('button', { name: '近 7 天' }));
    await waitFor(() => {
      expect(screen.getByTestId('location-probe')).toHaveTextContent(
        routes.linkStats(1, 'AbC12345'),
      );
      expect(screen.getByTestId('location-probe')).not.toHaveTextContent('from=');
    });
    expect(screen.queryByLabelText('起始日期')).not.toBeInTheDocument();
    expect(fetchSpy).toHaveBeenCalled();
  });

  it('blocks stats fetch and displays validation alert when opened with invalid custom URL params', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: true, risk_scan: true, email: false },
        });
      }
      if (url === '/api/v1/links/AbC12345') {
        return jsonResponse({
          code: 'AbC12345',
          url: 'https://example.com/promo',
          status: 'active',
          created_at: '2026-10-01T08:00:00Z',
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderStatsPage(1, 'AbC12345', 'owner', '?range=custom&from=2026-11-20&to=2026-11-10');

    expect(await screen.findByRole('alert')).toHaveTextContent('起始日期不能晚于结束日期');
    expect(fetchSpy.mock.calls.some(([input]) => String(input).includes('/stats'))).toBe(false);
  });

  it('passes effectiveDomainId=0 into LinkFormDialog when editing a default-domain link with ?domain_id=0', async () => {
    const user = userEvent.setup();
    const patchUrls: string[] = [];

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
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
      if (url === '/api/v1/tags') {
        return jsonResponse({ items: [] });
      }
      if (url === '/api/v1/links/promo?domain_id=0' && init?.method === 'PATCH') {
        patchUrls.push(url);
        return jsonResponse({
          code: 'promo',
          url: 'https://example.com/promo-v2',
          title: '新标题',
          version: 2,
          status: 'active',
          created_at: '2026-12-03T08:00:00Z',
        });
      }
      if (url === '/api/v1/links/promo?domain_id=0') {
        return jsonResponse({
          code: 'promo',
          url: 'https://example.com/promo',
          title: '原标题',
          version: 1,
          status: 'active',
          created_at: '2026-12-03T08:00:00Z',
        });
      }
      throw new Error(`unexpected fetch: ${init?.method ?? 'GET'} ${url}`);
    });

    renderStatsPage(1, 'promo', 'owner', '?domain_id=0');

    await user.click(await screen.findByRole('button', { name: '编辑' }));
    const titleInput = await screen.findByLabelText('标题 / 备注（可选）');
    await user.clear(titleInput);
    await user.type(titleInput, '新标题');
    await user.click(screen.getByRole('button', { name: '保存修改' }));

    await waitFor(() => {
      expect(patchUrls).toEqual(['/api/v1/links/promo?domain_id=0']);
    });
  });

  it('does not fetch stats when detail lookup fails with 409 ambiguous code', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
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
      if (url === '/api/v1/links/promo') {
        return jsonResponse(
          { code: 'LINK_CODE_AMBIGUOUS', message: 'ambiguous code across domains' },
          409,
        );
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderStatsPage(1, 'promo');

    expect(await screen.findByText(/加载短链详情失败/)).toBeInTheDocument();
    expect(fetchSpy.mock.calls.some(([input]) => String(input).includes('/stats'))).toBe(false);
  });
});
