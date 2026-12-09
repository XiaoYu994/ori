import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { TooltipProvider } from '@/components/ui/tooltip';
import { apiRequest } from '@/lib/api-client';
import { ENDPOINTS } from '@/lib/endpoints';
import { jsonResponse } from '@/test/test-utils';
import { OrgRouteGuard, RootRedirect, UserRouteGuard } from './AuthGuard';
import { ROUTE_PATTERNS } from './routes';

function LocationProbe({ testId }: { testId: string }) {
  const location = useLocation();
  return <div data-testid={testId}>{location.pathname + location.search}</div>;
}

function ExpireSessionTrigger() {
  return (
    <button
      type="button"
      onClick={() => {
        void apiRequest(ENDPOINTS.members.list, { orgId: 3 }).catch(() => {});
      }}
    >
      触发接口 401
    </button>
  );
}

function renderWithGuard(initialEntry: string) {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  });

  return render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider delayDuration={0}>
        <MemoryRouter initialEntries={[initialEntry]}>
          <Routes>
            <Route path={ROUTE_PATTERNS.root} element={<RootRedirect />} />
            <Route path={ROUTE_PATTERNS.login} element={<LocationProbe testId="login-page" />} />
            <Route
              path={ROUTE_PATTERNS.onboarding}
              element={<div data-testid="onboarding-page">onboarding</div>}
            />
            <Route path={ROUTE_PATTERNS.orgRoot} element={<OrgRouteGuard />}>
              <Route path="links" element={<div data-testid="org-links-page">links</div>} />
              <Route path="members" element={<ExpireSessionTrigger />} />
            </Route>
            <Route element={<UserRouteGuard />}>
              <Route
                path={ROUTE_PATTERNS.accountSettings}
                element={<div data-testid="account-settings-page">account settings</div>}
              />
            </Route>
          </Routes>
        </MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

describe('AuthGuard', () => {
  afterEach(() => {
    localStorage.clear();
    vi.restoreAllMocks();
  });

  it('redirects unauthenticated org route to /login with encoded return_to', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401),
    );

    renderWithGuard('/orgs/2/members?tab=invitations');

    expect(await screen.findByTestId('login-page')).toHaveTextContent(
      '/login?return_to=%2Forgs%2F2%2Fmembers%3Ftab%3Dinvitations',
    );
  });

  it('redirects authenticated user without organizations to /onboarding', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({
        user: { id: 1, email: 'new@example.com', name: 'Newbie' },
        expires_at: '2026-12-01T00:00:00Z',
        organizations: [],
      }),
    );

    renderWithGuard('/orgs/1/links');

    expect(await screen.findByTestId('onboarding-page')).toBeInTheDocument();
  });

  it('falls back to first organization when :orgId is not in user memberships', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({
        user: { id: 7, email: 'alice@example.com', name: 'Alice' },
        expires_at: '2026-12-01T00:00:00Z',
        organizations: [
          { id: 3, name: 'Beta Org', role: 'owner', link_usage: 5, link_quota: 1000 },
        ],
      }),
    );

    renderWithGuard('/orgs/999/members');

    expect(await screen.findByTestId('org-links-page')).toBeInTheDocument();
    expect(screen.getAllByText('Beta Org').length).toBeGreaterThan(0);
  });

  it('redirects to /login preserving return_to when a mid-session API call returns 401', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 7, email: 'alice@example.com', name: 'Alice' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [
            { id: 3, name: 'Beta Org', role: 'owner', link_usage: 5, link_quota: 1000 },
          ],
        });
      }
      if (url === ENDPOINTS.members.list) {
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithGuard('/orgs/3/members');

    await user.click(await screen.findByRole('button', { name: '触发接口 401' }));

    expect(await screen.findByTestId('login-page')).toHaveTextContent(
      '/login?return_to=%2Forgs%2F3%2Fmembers',
    );
  });

  it('keeps rendering workspace when background /me refetch fails with cached data', async () => {
    let meCalls = 0;
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.auth.me) {
        meCalls += 1;
        if (meCalls === 1) {
          return jsonResponse({
            user: { id: 7, email: 'alice@example.com', name: 'Alice' },
            expires_at: '2026-12-01T00:00:00Z',
            organizations: [
              { id: 3, name: 'Beta Org', role: 'owner', link_usage: 5, link_quota: 1000 },
            ],
          });
        }
        return jsonResponse({ code: 'INTERNAL_ERROR', message: 'internal error' }, 500);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <TooltipProvider delayDuration={0}>
          <MemoryRouter initialEntries={['/orgs/3/links']}>
            <Routes>
              <Route path={ROUTE_PATTERNS.orgRoot} element={<OrgRouteGuard />}>
                <Route path="links" element={<div data-testid="org-links-page">links</div>} />
              </Route>
            </Routes>
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    );

    expect(await screen.findByTestId('org-links-page')).toBeInTheDocument();

    await queryClient.invalidateQueries({ queryKey: ['auth', 'me'] });
    expect(await screen.findByTestId('org-links-page')).toBeInTheDocument();
    expect(screen.queryByText(/加载会话失败/)).not.toBeInTheDocument();
  });

  it('redirects to /login when receiving cross-tab logout storage event', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (String(input) === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 7, email: 'alice@example.com', name: 'Alice' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [
            { id: 3, name: 'Beta Org', role: 'owner', link_usage: 5, link_quota: 1000 },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithGuard('/orgs/3/members');
    expect(await screen.findByRole('button', { name: '触发接口 401' })).toBeInTheDocument();

    fireEvent(
      window,
      new StorageEvent('storage', {
        key: 'ori:auth-logout-ts',
        newValue: String(Date.now()),
      }),
    );

    expect(await screen.findByTestId('login-page')).toHaveTextContent(
      '/login?return_to=%2Forgs%2F3%2Fmembers',
    );
  });

  it('allows authenticated user without organizations to enter UserRouteGuard routes without org sidebar', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({
        user: { id: 1, email: '', name: '+86****8000' },
        expires_at: '2026-12-01T00:00:00Z',
        organizations: [],
      }),
    );

    renderWithGuard(ROUTE_PATTERNS.accountSettings);

    expect(await screen.findByTestId('account-settings-page')).toBeInTheDocument();
    expect(screen.queryByRole('navigation', { name: '主导航' })).not.toBeInTheDocument();
  });

  it('renders shared org sidebar layout inside UserRouteGuard when user has organizations', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 7, email: 'alice@example.com', name: 'Alice' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [
            { id: 3, name: 'Beta Org', role: 'owner', link_usage: 5, link_quota: 1000 },
          ],
        });
      }
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: true, risk_scan: true, email: false },
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithGuard(ROUTE_PATTERNS.accountSettings);

    expect(await screen.findByTestId('account-settings-page')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: '短链管理' })).toHaveAttribute('href', '/orgs/3/links');
  });

  it('redirects unauthenticated UserRouteGuard route to /login with return_to', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401),
    );

    renderWithGuard(ROUTE_PATTERNS.accountSettings);

    expect(await screen.findByTestId('login-page')).toHaveTextContent(
      '/login?return_to=%2Fsettings%2Faccount',
    );
  });

  it('refreshes /me cache when peer tab broadcasts session change', async () => {
    let meCalls = 0;
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.auth.me) {
        meCalls++;
        return jsonResponse({
          user: { id: 7, email: 'alice@example.com', name: 'Alice' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [
            { id: 3, name: 'Beta Org', role: 'owner', link_usage: 5, link_quota: 1000 },
          ],
        });
      }
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: true, risk_scan: true, email: false },
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithGuard('/orgs/3/members');
    expect(await screen.findByRole('button', { name: '触发接口 401' })).toBeInTheDocument();
    expect(meCalls).toBe(1);

    fireEvent(
      window,
      new StorageEvent('storage', {
        key: 'ori:auth-session-ts',
        newValue: String(Date.now()),
      }),
    );

    await waitFor(() => {
      expect(meCalls).toBeGreaterThanOrEqual(2);
    });
  });

  it('evicts previous user account and org caches while preserving capabilities when user ID switches', async () => {
    let currentUser = { id: 7, email: 'alice@example.com', name: 'Alice' };
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: currentUser,
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [
            { id: 3, name: 'Demo Org', role: 'owner', link_usage: 5, link_quota: 1000 },
          ],
        });
      }
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: true, risk_scan: true, email: false },
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    });
    queryClient.setQueryData(['capabilities'], {
      auth_methods: [],
      features: { analytics: true, webhooks: true, risk_scan: true, email: false },
    });
    queryClient.setQueryData(['account', 'identities', 7], { items: [{ id: 10 }] });
    queryClient.setQueryData(['orgs', 3, 'links', 'list', 'active'], { pages: [], pageParams: [] });

    render(
      <QueryClientProvider client={queryClient}>
        <TooltipProvider delayDuration={0}>
          <MemoryRouter initialEntries={['/orgs/3/links']}>
            <Routes>
              <Route path={ROUTE_PATTERNS.orgRoot} element={<OrgRouteGuard />}>
                <Route path="links" element={<div data-testid="org-links-page">links</div>} />
              </Route>
            </Routes>
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    );

    expect(await screen.findByTestId('org-links-page')).toBeInTheDocument();
    expect(queryClient.getQueryData(['account', 'identities', 7])).toBeDefined();
    expect(queryClient.getQueryData(['orgs', 3, 'links', 'list', 'active'])).toBeDefined();

    currentUser = { id: 8, email: 'bob@example.com', name: 'Bob' };
    fireEvent(
      window,
      new StorageEvent('storage', {
        key: 'ori:auth-session-ts',
        newValue: String(Date.now()),
      }),
    );

    await waitFor(() => {
      expect(queryClient.getQueryData(['account', 'identities', 7])).toBeUndefined();
      expect(queryClient.getQueryData(['orgs', 3, 'links', 'list', 'active'])).toBeUndefined();
    });
    expect(queryClient.getQueryData(['capabilities'])).toBeDefined();
    expect(queryClient.getQueryData<{ user: { id: number } }>(['auth', 'me'])?.user.id).toBe(8);
  });
});
