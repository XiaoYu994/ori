import { screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Route, Routes, useLocation } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ROUTE_PATTERNS, routes } from '@/app/routes';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import type { OrgOverview } from './api';
import { OverviewPage } from './OverviewPage';

function LocationProbe() {
  const location = useLocation();
  return <div data-testid="location-probe">{location.pathname + location.search}</div>;
}

function makeSampleOverview(days: 7 | 30 | 90): OrgOverview {
  return {
    days,
    from: '2026-11-22',
    to: '2026-11-28',
    previous_from: '2026-11-15',
    previous_to: '2026-11-21',
    summary: {
      clicks: days === 30 ? 320 : 120,
      bot_clicks: 20,
      previous_clicks: 80,
      previous_bot_clicks: 10,
      clicks_change_pct: 50,
      human_clicks_change_pct: 42.9,
      unique_visitors: 64,
      previous_unique_visitors: 50,
      unique_visitors_change_pct: 28,
      total_links: 10,
      active_links: 7,
      disabled_links: 1,
      expired_links: 1,
      banned_links: 1,
      link_usage: 12,
      link_quota: 100,
    },
    daily: [
      {
        day: '2026-11-22',
        clicks: 40,
        bot_clicks: 5,
        visitors: 20,
        previous_day: '2026-11-15',
        previous_clicks: 25,
        previous_bot_clicks: 2,
        previous_visitors: 15,
        ma7_clicks: 32.5,
        ma7_human_clicks: 28.1,
      },
      {
        day: '2026-11-28',
        clicks: 80,
        bot_clicks: 15,
        visitors: 44,
        previous_day: '2026-11-21',
        previous_clicks: 55,
        previous_bot_clicks: 8,
        previous_visitors: 35,
        ma7_clicks: 48.0,
        ma7_human_clicks: 41.2,
      },
    ],
    dimensions: {
      referrers_total: 100,
      countries_total: 100,
      browsers_total: 100,
      devices_total: 120,
      os_total: 100,
      triggers_total: 100,
      referrers: [{ value: 'news.ycombinator.com', clicks: 60, previous_clicks: 40 }],
      countries: [{ value: 'CN', clicks: 70, previous_clicks: 45 }],
      devices: [
        { value: 'mobile', clicks: 75, previous_clicks: 50 },
        { value: 'desktop', clicks: 25, previous_clicks: 20 },
        { value: 'bot', clicks: 20, previous_clicks: 10 },
      ],
      os: [{ value: 'ios', clicks: 75, previous_clicks: 50 }],
      browsers: [{ value: 'wechat', clicks: 65, previous_clicks: 40 }],
      triggers: [
        { value: 'click', clicks: 70, previous_clicks: 50 },
        { value: 'qr', clicks: 30, previous_clicks: 20 },
      ],
    },
    top_links: [
      {
        rank: 1,
        code: 'AbC123xy',
        url: 'https://example.com/promo',
        title: '双十一主会场',
        status: 'active',
        clicks: 90,
        bot_clicks: 10,
        previous_clicks: 60,
        previous_bot_clicks: 5,
        clicks_change_pct: 50,
        total_clicks: 200,
        tags: [{ id: 3, name: '活动推广', color: 'peach' }],
      },
    ],
    tags: [
      {
        rank: 1,
        id: 3,
        name: '活动推广',
        color: 'peach',
        link_count: 4,
        active_link_count: 3,
        clicks: 90,
        bot_clicks: 10,
        previous_clicks: 60,
        previous_bot_clicks: 5,
        clicks_change_pct: 50,
      },
    ],
    untagged: {
      link_count: 6,
      active_link_count: 4,
      clicks: 30,
      bot_clicks: 10,
      previous_clicks: 20,
      previous_bot_clicks: 5,
      clicks_change_pct: 50,
    },
  };
}

function renderOverviewPage(orgId = 1, initialRoute = routes.orgOverview(orgId)) {
  return renderWithOrg(
    <>
      <Routes>
        <Route path={ROUTE_PATTERNS.orgOverview} element={<OverviewPage />} />
      </Routes>
      <LocationProbe />
    </>,
    { orgId, route: initialRoute },
  );
}

describe('OverviewPage', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('skips overview API call and renders disabled state when features.analytics is false', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (String(input) === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: false, webhooks: true, risk_scan: true, email: false },
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderOverviewPage(1);

    expect(await screen.findByText('访问统计暂未开启')).toBeInTheDocument();
    expect(
      fetchSpy.mock.calls.some(([input]) => String(input).includes('/analytics/overview')),
    ).toBe(false);
  });

  it('renders KPIs, tag breakdown, top links, dimension tabs, hide-bots filter and syncs range to URL', async () => {
    const user = userEvent.setup();
    const requestedDays: string[] = [];

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: true, risk_scan: true, email: false },
          public_base_url: 'https://s.example.com',
        });
      }
      if (url.startsWith('/api/v1/analytics/overview')) {
        const parsed = new URL(url, 'http://localhost');
        const daysParam = parsed.searchParams.get('days') ?? '7';
        requestedDays.push(daysParam);
        const days = daysParam === '30' ? 30 : daysParam === '90' ? 90 : 7;
        return jsonResponse(makeSampleOverview(days));
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderOverviewPage(1, `${routes.orgOverview(1)}?range=30d`);

    expect(await screen.findByText('320')).toBeInTheDocument();
    expect(requestedDays).toContain('30');
    expect(screen.getByText('64')).toBeInTheDocument();
    expect(screen.getByText('真人访问占比')).toBeInTheDocument();
    expect(screen.getByText('93.8%')).toBeInTheDocument();
    expect(screen.getByText('真人 300 · 爬虫 20')).toBeInTheDocument();
    expect(screen.getByText('s.example.com/r/AbC123xy')).toBeInTheDocument();
    expect(screen.getByText('news.ycombinator.com')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /查看全部短链排行/ })).toHaveAttribute(
      'href',
      '/orgs/1/links?sort=clicks',
    );
    const triggerCard = screen.getByText('访问方式分布').closest<HTMLElement>('.ink-box');
    expect(triggerCard).toBeTruthy();
    if (triggerCard) {
      expect(
        within(triggerCard).getByRole('img', { name: /直接访问 70%.*二维码扫码 30%/ }),
      ).toBeInTheDocument();
      expect(within(triggerCard).getByText('直接访问')).toBeInTheDocument();
      expect(within(triggerCard).getByText('二维码扫码')).toBeInTheDocument();
      expect(within(triggerCard).getByText('70')).toBeInTheDocument();
      expect(within(triggerCard).getByText('30')).toBeInTheDocument();
    }
    expect(screen.getByText('未打标短链')).toBeInTheDocument();
    expect(screen.getByText('3 / 4 条活跃')).toBeInTheDocument();

    // 切换设备/浏览器维度 Tab。
    await user.click(screen.getByRole('button', { name: '浏览器' }));
    expect(screen.getByText('微信内浏览')).toBeInTheDocument();

    // 开启「隐藏爬虫」：320 - 20 = 300 真人点击。
    await user.click(screen.getByRole('switch', { name: '隐藏爬虫' }));
    expect(screen.getByText('300')).toBeInTheDocument();

    // 切换时间窗口到近 90 天并同步 URL Query。
    await user.click(screen.getByRole('button', { name: '近 90 天' }));
    await waitFor(() => {
      expect(screen.getByTestId('location-probe')).toHaveTextContent('/orgs/1/overview?range=90d');
    });
    expect(requestedDays).toContain('90');
    expect(screen.getByRole('button', { name: '组织趋势图统计口径' })).toBeInTheDocument();

    // 切回默认近 7 天应清理 URL range 参数。
    await user.click(screen.getByRole('button', { name: '近 7 天' }));
    await waitFor(() => {
      expect(screen.getByTestId('location-probe')).toHaveTextContent('/orgs/1/overview');
      expect(screen.getByTestId('location-probe')).not.toHaveTextContent('range=');
    });
  });

  it('shows ErrorAlert with retry when overview API fails', async () => {
    const user = userEvent.setup();
    let fail = true;

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: false, risk_scan: false, email: false },
        });
      }
      if (url.startsWith('/api/v1/analytics/overview')) {
        if (fail) {
          return jsonResponse({ code: 'INTERNAL_ERROR', message: 'db timeout' }, 500);
        }
        return jsonResponse(makeSampleOverview(7));
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderOverviewPage(1);

    expect(await screen.findByText(/加载组织数据概览失败/)).toBeInTheDocument();
    fail = false;
    await user.click(screen.getByRole('button', { name: '重试' }));
    const totalHeading = await screen.findByText('近 7 天总点击');
    const totalCard = totalHeading.closest<HTMLElement>('.ink-box');
    expect(totalCard).toBeTruthy();
    if (totalCard) {
      expect(within(totalCard).getByText('120')).toBeInTheDocument();
    }
  });

  it('re-sorts top links and tags by human clicks when hideBots is toggled and avoids bogus device long-tail', async () => {
    const user = userEvent.setup();
    const base = makeSampleOverview(7);
    const data: OrgOverview = {
      ...base,
      summary: {
        ...base.summary,
        clicks: 200,
        bot_clicks: 100,
      },
      dimensions: {
        ...base.dimensions,
        // 刻意使 devices_total - bot = 90，而 summary.clicks - summary.bot_clicks = 100，
        // 验证开启隐藏机器人后不会把差值误渲染为「长尾归类」。
        devices_total: 110,
        devices: [
          { value: 'mobile', clicks: 70, previous_clicks: 50 },
          { value: 'desktop', clicks: 20, previous_clicks: 10 },
          { value: 'bot', clicks: 20, previous_clicks: 10 },
        ],
      },
      top_links: [
        {
          rank: 1,
          code: 'BotHeavy1',
          url: 'https://example.com/bot-heavy',
          title: 'Bot 高占比链',
          status: 'active',
          clicks: 100,
          bot_clicks: 90,
          previous_clicks: 50,
          previous_bot_clicks: 40,
          clicks_change_pct: 100,
          total_clicks: 120,
          tags: [],
        },
        {
          rank: 2,
          code: 'HumanTop2',
          url: 'https://example.com/human-top',
          title: '真人高点击链',
          status: 'active',
          clicks: 80,
          bot_clicks: 10,
          previous_clicks: 60,
          previous_bot_clicks: 5,
          clicks_change_pct: 33.3,
          total_clicks: 90,
          tags: [],
        },
      ],
      tags: [
        {
          rank: 1,
          id: 1,
          name: '爬虫居多标签',
          color: 'slate',
          link_count: 2,
          active_link_count: 2,
          clicks: 100,
          bot_clicks: 90,
          previous_clicks: 50,
          previous_bot_clicks: 40,
          clicks_change_pct: 100,
        },
        {
          rank: 2,
          id: 2,
          name: '真人主流标签',
          color: 'mint',
          link_count: 3,
          active_link_count: 3,
          clicks: 80,
          bot_clicks: 10,
          previous_clicks: 60,
          previous_bot_clicks: 5,
          clicks_change_pct: 33.3,
        },
      ],
    };

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: false, risk_scan: false, email: false },
          public_base_url: 'https://s.example.com',
        });
      }
      if (url.startsWith('/api/v1/analytics/overview')) {
        return jsonResponse(data);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderOverviewPage(1);

    await screen.findByText('s.example.com/r/BotHeavy1');
    const getLinkOrder = () =>
      screen
        .getAllByRole('link', { name: /s\.example\.com\/r\// })
        .map((el) => el.getAttribute('href'));
    expect(getLinkOrder()).toEqual(['/orgs/1/links/BotHeavy1', '/orgs/1/links/HumanTop2']);

    const getTagOrder = () => screen.getAllByText(/标签$/).map((el) => el.textContent);
    expect(getTagOrder()).toEqual(['爬虫居多标签', '真人主流标签']);

    await user.click(screen.getByRole('switch', { name: '隐藏爬虫' }));

    expect(getLinkOrder()).toEqual(['/orgs/1/links/HumanTop2', '/orgs/1/links/BotHeavy1']);
    expect(getTagOrder()).toEqual(['真人主流标签', '爬虫居多标签']);
    const devicesHeading = screen.getByText('设备与客户端分布');
    const devicesCard = devicesHeading.closest<HTMLElement>('.ink-box');
    expect(devicesCard).toBeTruthy();
    if (devicesCard) {
      expect(within(devicesCard).queryByText(/长尾归类/)).not.toBeInTheDocument();
      expect(within(devicesCard).getByText('70')).toBeInTheDocument();
    }
  });

  it('folds tag tiles beyond 6 by default and reveals remaining tags on expand', async () => {
    const user = userEvent.setup();
    const base = makeSampleOverview(7);
    const data: OrgOverview = {
      ...base,
      tags: Array.from({ length: 7 }, (_, idx) => ({
        rank: idx + 1,
        id: idx + 1,
        name: `业务标签${idx + 1}`,
        color: 'mint' as const,
        link_count: 2,
        active_link_count: 2,
        clicks: 100 - idx * 10,
        bot_clicks: 0,
        previous_clicks: 80,
        previous_bot_clicks: 0,
        clicks_change_pct: 10,
      })),
      untagged: {
        link_count: 0,
        active_link_count: 0,
        clicks: 0,
        bot_clicks: 0,
        previous_clicks: 0,
        previous_bot_clicks: 0,
      },
    };

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: false, risk_scan: false, email: false },
        });
      }
      if (url.startsWith('/api/v1/analytics/overview')) {
        return jsonResponse(data);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderOverviewPage(1);

    expect(await screen.findByText('业务标签1')).toBeInTheDocument();
    expect(screen.getByText('业务标签6')).toBeInTheDocument();
    expect(screen.queryByText('业务标签7')).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /展开其余 1 项/ }));
    expect(screen.getByText('业务标签7')).toBeInTheDocument();
  });

  it('renders cross-domain top links with custom domain host and disambiguated domain_id hrefs', async () => {
    const consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => undefined);
    const base = makeSampleOverview(7);
    const data: OrgOverview = {
      ...base,
      top_links: [
        {
          rank: 1,
          code: 'promo',
          domain_id: 42,
          domain_host: 'go.acme.com',
          url: 'https://acme.example/custom-promo',
          title: '自定义域活动页',
          status: 'active',
          clicks: 80,
          bot_clicks: 0,
          previous_clicks: 40,
          previous_bot_clicks: 0,
          clicks_change_pct: 100,
          total_clicks: 80,
          tags: [],
        },
        {
          rank: 2,
          code: 'promo',
          url: 'https://acme.example/default-promo',
          title: '默认域活动页',
          status: 'active',
          clicks: 50,
          bot_clicks: 0,
          previous_clicks: 25,
          previous_bot_clicks: 0,
          clicks_change_pct: 100,
          total_clicks: 50,
          tags: [],
        },
      ],
    };

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: false,
            email: false,
            domains: true,
          },
          public_base_url: 'https://s.example.com',
        });
      }
      if (url.startsWith('/api/v1/analytics/overview')) {
        return jsonResponse(data);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderOverviewPage(1);

    expect(await screen.findByText(/自定义域活动页/)).toBeInTheDocument();
    expect(screen.getByText(/默认域活动页/)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /go\.acme\.com\/promo/ })).toHaveAttribute(
      'href',
      '/orgs/1/links/promo?domain_id=42',
    );
    expect(screen.getByRole('link', { name: /s\.example\.com\/r\/promo/ })).toHaveAttribute(
      'href',
      '/orgs/1/links/promo?domain_id=0',
    );
    expect(
      consoleErrorSpy.mock.calls.some((args) =>
        args.some((arg) => typeof arg === 'string' && arg.includes('same key')),
      ),
    ).toBe(false);
  });
});
