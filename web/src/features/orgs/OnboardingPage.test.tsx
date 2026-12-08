import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ROUTE_PATTERNS } from '@/app/routes';
import { ENDPOINTS } from '@/lib/endpoints';
import { jsonResponse } from '@/test/test-utils';
import { OnboardingPage } from './OnboardingPage';

function LocationProbe({ testId }: { testId: string }) {
  const loc = useLocation();
  return <div data-testid={testId}>{loc.pathname + loc.search}</div>;
}

function renderOnboarding() {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  });
  const view = render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={[ROUTE_PATTERNS.onboarding]}>
        <Routes>
          <Route path={ROUTE_PATTERNS.onboarding} element={<OnboardingPage />} />
          <Route path={ROUTE_PATTERNS.login} element={<LocationProbe testId="login-page" />} />
          <Route path="/orgs/:orgId/links" element={<LocationProbe testId="links-page" />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return { queryClient, ...view };
}

describe('OnboardingPage', () => {
  afterEach(() => {
    localStorage.clear();
    vi.restoreAllMocks();
  });

  it('redirects to /login when initial /me returns 401', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401),
    );

    renderOnboarding();

    expect(await screen.findByTestId('login-page')).toHaveTextContent('/login');
  });

  it('shows retryable ErrorAlert with request ID when initial /me fails with 500', async () => {
    const user = userEvent.setup();
    let fail = true;
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (String(input) === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [],
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: true,
            email: false,
            events: false,
          },
          auth: { demo: false, registration_mode: 'open', allow_org_create: true },
        });
      }
      if (String(input) === ENDPOINTS.auth.me) {
        if (fail) {
          return new Response(
            JSON.stringify({ code: 'INTERNAL_ERROR', message: 'internal error' }),
            {
              status: 500,
              headers: {
                'Content-Type': 'application/json',
                'X-Request-ID': 'req-me-500',
              },
            },
          );
        }
        return jsonResponse({
          user: { id: 1, email: 'new@example.com', name: 'Newbie' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [],
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderOnboarding();

    expect(await screen.findByText(/加载会话失败/)).toBeInTheDocument();
    expect(screen.getByText(/req-me-500/)).toBeInTheDocument();

    fail = false;
    await user.click(screen.getByRole('button', { name: '重试' }));
    expect(await screen.findByText('创建你的第一个组织')).toBeInTheDocument();
  });

  it('stays on onboarding instead of looping to /login when background /me refetch fails with cached data', async () => {
    let meCalls = 0;
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (String(input) === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [],
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: true,
            email: false,
            events: false,
          },
          auth: { demo: false, registration_mode: 'open', allow_org_create: true },
        });
      }
      if (String(input) === ENDPOINTS.auth.me) {
        meCalls += 1;
        if (meCalls === 1) {
          return jsonResponse({
            user: { id: 1, email: 'new@example.com', name: 'Newbie' },
            expires_at: '2026-12-01T00:00:00Z',
            organizations: [],
          });
        }
        return jsonResponse({ code: 'INTERNAL_ERROR', message: 'internal error' }, 500);
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    const { queryClient } = renderOnboarding();
    expect(await screen.findByText('创建你的第一个组织')).toBeInTheDocument();

    await queryClient.invalidateQueries({ queryKey: ['auth', 'me'] });
    expect(await screen.findByText('创建你的第一个组织')).toBeInTheDocument();
    expect(screen.queryByTestId('login-page')).not.toBeInTheDocument();
  });

  it('rejects org names exceeding 100 UTF-8 bytes without calling POST /api/v1/orgs and creates valid org', async () => {
    const user = userEvent.setup();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [],
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: true,
            email: false,
            events: false,
          },
          auth: { demo: false, registration_mode: 'open', allow_org_create: true },
        });
      }
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 1, email: 'new@example.com', name: 'Newbie' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [],
        });
      }
      if (url === ENDPOINTS.orgs.listCreate && init?.method === 'POST') {
        return jsonResponse(
          {
            id: 10,
            name: 'Acme Studio',
            role: 'owner',
            created_at: '2026-11-27T08:00:00Z',
          },
          201,
        );
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderOnboarding();

    const input = await screen.findByLabelText('组织名称');
    await user.type(input, '中'.repeat(34));
    await user.click(screen.getByRole('button', { name: /创建组织并进入工作台/ }));

    expect(await screen.findByText('组织名称过长，请精简后再试')).toBeInTheDocument();
    expect(fetchSpy).not.toHaveBeenCalledWith(
      ENDPOINTS.orgs.listCreate,
      expect.objectContaining({ method: 'POST' }),
    );

    await user.clear(input);
    await user.type(input, 'Acme Studio');
    await user.click(screen.getByRole('button', { name: /创建组织并进入工作台/ }));

    expect(await screen.findByTestId('links-page')).toHaveTextContent('/orgs/10/links');
  });

  it('redirects to /login preserving return_to when POST /api/v1/orgs returns 401', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [],
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: true,
            email: false,
            events: false,
          },
          auth: { demo: false, registration_mode: 'open', allow_org_create: true },
        });
      }
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 1, email: 'new@example.com', name: 'Newbie' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [],
        });
      }
      if (url === ENDPOINTS.orgs.listCreate && init?.method === 'POST') {
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderOnboarding();

    await user.type(await screen.findByLabelText('组织名称'), 'Acme Studio');
    await user.click(screen.getByRole('button', { name: /创建组织并进入工作台/ }));

    await waitFor(() => {
      expect(screen.getByTestId('login-page')).toHaveTextContent('/login?return_to=%2Fonboarding');
    });
  });

  it('hides org creation form when allow_org_create is false in invite_only mode', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [],
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: true,
            email: false,
            events: false,
          },
          auth: { demo: false, registration_mode: 'invite_only', allow_org_create: false },
        });
      }
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 1, email: 'invited@example.com', name: 'Invited' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderOnboarding();

    expect(await screen.findByText('当前账号暂未加入组织')).toBeInTheDocument();
    expect(screen.queryByLabelText('组织名称')).not.toBeInTheDocument();
  });
});
