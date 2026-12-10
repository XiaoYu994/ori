import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { TooltipProvider } from '@/components/ui/tooltip';
import { resetRateLimit } from '@/lib/rate-limit';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import { ConsoleLayout } from './ConsoleLayout';
import { OrgContext } from './org-context';
import { ROUTE_PATTERNS } from './routes';

describe('ConsoleLayout', () => {
  afterEach(() => {
    resetRateLimit();
    vi.restoreAllMocks();
  });

  it('hides Webhooks navigation item when features.webhooks is false', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (String(input) === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: true,
            email: false,
            events: false,
          },
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(<ConsoleLayout />, { orgId: 4, role: 'owner' });

    expect(screen.getByRole('link', { name: '短链管理' })).toBeInTheDocument();
    expect(screen.getByRole('link', { name: '成员与邀请' })).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'API Keys' })).toBeInTheDocument();
    expect(screen.getByRole('link', { name: '审计日志' })).toBeInTheDocument();

    await waitFor(() => {
      expect(screen.queryByRole('link', { name: 'Webhooks' })).not.toBeInTheDocument();
    });
  });

  it('renders Webhooks navigation item when features.webhooks is true', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (String(input) === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: {
            analytics: true,
            webhooks: true,
            risk_scan: true,
            email: false,
            events: false,
          },
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(<ConsoleLayout />, { orgId: 4, role: 'owner' });

    const webhooksLink = await screen.findByRole('link', { name: 'Webhooks' });
    expect(webhooksLink).toHaveAttribute('href', '/orgs/4/webhooks');
    const overviewLink = screen.getByRole('link', { name: '数据概览' });
    expect(overviewLink).toHaveAttribute('href', '/orgs/4/overview');
  });

  it('hides Overview navigation item when features.analytics is false', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (String(input) === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: {
            analytics: false,
            webhooks: false,
            risk_scan: true,
            email: false,
            events: false,
          },
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(<ConsoleLayout />, { orgId: 4, role: 'owner' });

    expect(screen.getByRole('link', { name: '短链管理' })).toBeInTheDocument();
    await waitFor(() => {
      expect(screen.queryByRole('link', { name: '数据概览' })).not.toBeInTheDocument();
    });
  });

  it('explains disabled creation quota accurately when link_quota is 0', () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({
        auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
        features: {
          analytics: true,
          webhooks: false,
          risk_scan: true,
          email: false,
          events: false,
        },
      }),
    );

    renderWithOrg(<ConsoleLayout />, { orgId: 4, role: 'owner', linkUsage: 0, linkQuota: 0 });

    expect(screen.getByText('当前组织未开放创建额度，请联系管理员调整')).toBeInTheDocument();
    expect(screen.queryByText(/下月 1 日/)).not.toBeInTheDocument();
  });

  it('isolates child page render crashes inside section ErrorBoundary and recovers on navigation', async () => {
    const user = userEvent.setup();
    vi.spyOn(console, 'error').mockImplementation(() => {});
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({
        auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
        features: {
          analytics: true,
          webhooks: false,
          risk_scan: true,
          email: false,
          events: false,
        },
      }),
    );

    function CrashPage(): never {
      throw new Error('render boom');
    }

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <TooltipProvider delayDuration={0}>
          <MemoryRouter initialEntries={['/orgs/4/links']}>
            <OrgContext.Provider
              value={{
                user: { id: 7, email: 'alice@example.com', name: 'Alice' },
                org: { id: 4, name: 'Acme', role: 'owner', link_usage: 0, link_quota: 1000 },
                organizations: [
                  { id: 4, name: 'Acme', role: 'owner', link_usage: 0, link_quota: 1000 },
                ],
              }}
            >
              <Routes>
                <Route path={ROUTE_PATTERNS.orgRoot} element={<ConsoleLayout />}>
                  <Route path="links" element={<CrashPage />} />
                  <Route path="members" element={<div>members ok</div>} />
                </Route>
              </Routes>
            </OrgContext.Provider>
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    );

    expect(await screen.findByText('页面加载遇到了点小波折')).toBeInTheDocument();
    const membersNav = screen.getByRole('link', { name: '成员与邀请' });
    expect(membersNav).toBeInTheDocument();

    await user.click(membersNav);
    expect(await screen.findByText('members ok')).toBeInTheDocument();
  });

  it('displays global rate-limit countdown banner when an API request receives 429', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      new Response(
        JSON.stringify({ code: 'RATE_LIMIT_EXCEEDED', message: 'rate limit exceeded' }),
        {
          status: 429,
          headers: {
            'Content-Type': 'application/json',
            'Retry-After': '9',
          },
        },
      ),
    );

    renderWithOrg(<ConsoleLayout />, { orgId: 4, role: 'owner' });

    const banner = await screen.findByRole('status');
    expect(banner).toHaveTextContent('操作过于频繁，请稍候片刻再试');
    expect(banner).toHaveTextContent('9s');
  });

  it('connects to /api/v1/events only when features.events is true', async () => {
    const requestedUrls: string[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      requestedUrls.push(url);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: true,
            email: false,
            events: true,
          },
        });
      }
      if (url === '/api/v1/events') {
        return new Response(new ReadableStream({ start() {} }), {
          status: 200,
          headers: { 'Content-Type': 'text/event-stream' },
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<ConsoleLayout />, { orgId: 4, role: 'owner' });

    await waitFor(() => {
      expect(requestedUrls).toContain('/api/v1/events');
    });
  });

  it('displays dismissible demo mode banner only for demo persona users', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'demo', kind: 'demo', login_url: '/api/v1/auth/demo/login' }],
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: true,
            email: false,
            events: false,
          },
          auth: {
            demo: true,
            demo_personas: [
              {
                role: 'owner',
                name: '演示所有者',
                email: 'demo-owner@ori.local',
                description: '完整权限',
              },
            ],
            demo_allowed_hosts: ['go.dev', 'github.com'],
          },
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const user = userEvent.setup();
    const { unmount } = renderWithOrg(<ConsoleLayout />, {
      orgId: 4,
      role: 'owner',
      userEmail: 'demo-owner@ori.local',
    });

    const banner = await screen.findByRole('status');
    expect(banner).toHaveTextContent('公开演示环境：支持创建短链与完整体验');
    expect(banner).toHaveTextContent('go.dev');

    await user.click(screen.getByRole('button', { name: '收起演示提示' }));
    expect(screen.queryByRole('status')).not.toBeInTheDocument();
    unmount();

    // 真实非演示账号即便在开启 DEMO_MODE 的实例中也不展示演示沙盒重置提示。
    renderWithOrg(<ConsoleLayout />, {
      orgId: 1,
      role: 'owner',
      userEmail: 'real-owner@example.com',
    });
    await waitFor(() => {
      expect(screen.queryByRole('link', { name: 'Webhooks' })).not.toBeInTheDocument();
    });
    expect(screen.queryByRole('status')).not.toBeInTheDocument();
  });

  it('shows custom domains navigation item only when features.domains is true', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [],
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: false,
            email: false,
            events: false,
            domains: true,
          },
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const { unmount } = renderWithOrg(<ConsoleLayout />, { orgId: 4, role: 'owner' });
    expect(await screen.findByRole('link', { name: '自定义域名' })).toHaveAttribute(
      'href',
      '/orgs/4/domains',
    );
    unmount();

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      jsonResponse({
        auth_methods: [],
        features: {
          analytics: true,
          webhooks: false,
          risk_scan: false,
          email: false,
          events: false,
          domains: false,
        },
      }),
    );
    renderWithOrg(<ConsoleLayout />, { orgId: 4, role: 'owner' });
    await waitFor(() => {
      expect(screen.queryByRole('link', { name: '自定义域名' })).not.toBeInTheDocument();
    });
  });

  it('isolates account settings and logout inside bottom user dropdown menu', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({
        auth_methods: [],
        features: { analytics: true, webhooks: false, risk_scan: false, email: false },
      }),
    );

    renderWithOrg(<ConsoleLayout />, { orgId: 4, role: 'owner' });

    // 侧边栏底部默认不直接裸露「退出登录」按钮，防止点击账号设置时误触登出。
    expect(screen.queryByRole('button', { name: '退出登录' })).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /账号菜单/ }));
    expect(await screen.findByRole('menuitem', { name: '账号设置' })).toBeInTheDocument();
    expect(screen.getByRole('menuitem', { name: '退出登录' })).toBeInTheDocument();
  });

  it('falls back to /links instead of staying on /webhooks when switching org with webhooks disabled', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (String(input) === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [],
          features: {
            analytics: true,
            webhooks: false,
            domains: false,
            risk_scan: false,
            email: false,
            events: false,
          },
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    function LocationDisplay() {
      const loc = useLocation();
      return <div data-testid="current-path">{loc.pathname}</div>;
    }

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const orgA = {
      id: 4,
      name: 'Alpha Org',
      role: 'owner' as const,
      link_usage: 0,
      link_quota: 100,
    };
    const orgB = {
      id: 9,
      name: 'Beta Org',
      role: 'owner' as const,
      link_usage: 0,
      link_quota: 100,
    };

    render(
      <QueryClientProvider client={queryClient}>
        <TooltipProvider delayDuration={0}>
          <MemoryRouter initialEntries={['/orgs/4/webhooks']}>
            <OrgContext.Provider
              value={{
                user: { id: 7, email: 'alice@example.com', name: 'Alice' },
                org: orgA,
                organizations: [orgA, orgB],
              }}
            >
              <Routes>
                <Route path={ROUTE_PATTERNS.orgRoot} element={<ConsoleLayout />}>
                  <Route path="links" element={<LocationDisplay />} />
                  <Route path="webhooks" element={<LocationDisplay />} />
                </Route>
              </Routes>
            </OrgContext.Provider>
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    );

    expect(await screen.findByTestId('current-path')).toHaveTextContent('/orgs/4/webhooks');
    await waitFor(() => {
      expect(screen.queryByRole('link', { name: 'Webhooks' })).not.toBeInTheDocument();
    });

    await user.click(screen.getByRole('button', { name: '当前组织 Alpha Org，点击切换' }));
    await user.click(await screen.findByRole('menuitem', { name: /Beta Org/ }));

    expect(await screen.findByTestId('current-path')).toHaveTextContent('/orgs/9/links');
  });
});
