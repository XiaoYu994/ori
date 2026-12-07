import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { authKeys } from '@/features/auth/api';
import { ENDPOINTS } from '@/lib/endpoints';
import { jsonResponse } from '@/test/test-utils';
import { AcceptInvitationPage } from './AcceptInvitationPage';

const TEST_TOKEN = `orii_${'ab'.repeat(32)}`;

function LocationEcho({ prefix }: { prefix: string }) {
  const loc = useLocation();
  return (
    <div>
      {prefix}:{loc.pathname + loc.search}
    </div>
  );
}

function renderAcceptPage(initialEntry: string) {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  });
  return {
    queryClient,
    ...render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter initialEntries={[initialEntry]}>
          <Routes>
            <Route path="/invitations/accept" element={<AcceptInvitationPage />} />
            <Route path="/login" element={<LocationEcho prefix="login" />} />
            <Route path="/orgs/:orgId/links" element={<LocationEcho prefix="links" />} />
            <Route path="/" element={<div>root</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    ),
  };
}

describe('AcceptInvitationPage', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('shows missing token notice without calling preview API', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (String(input) === ENDPOINTS.auth.me) {
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderAcceptPage('/invitations/accept');

    expect(await screen.findByText('邀请链接不完整')).toBeInTheDocument();
    expect(fetchSpy.mock.calls.some(([url]) => String(url) === ENDPOINTS.invitations.preview)).toBe(
      false,
    );
  });

  it('renders unified invalid state on 404 preview response', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.invitations.preview) {
        return jsonResponse(
          { code: 'INVITATION_INVALID', message: 'invitation is invalid or unavailable' },
          404,
        );
      }
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderAcceptPage(`/invitations/accept?token=${TEST_TOKEN}`);

    expect(await screen.findByText('该邀请链接无效或已失效')).toBeInTheDocument();
  });

  it('renders expired card when preview.expired is true', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.invitations.preview) {
        return jsonResponse({
          organization_name: 'Acme',
          role: 'member',
          requires_email: false,
          expires_at: '2026-11-01T00:00:00Z',
          expired: true,
        });
      }
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderAcceptPage(`/invitations/accept?token=${TEST_TOKEN}`);

    expect(await screen.findByText('加入「Acme」的邀请已过期')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /确认加入组织/ })).not.toBeInTheDocument();
  });

  it('redirects unauthenticated viewer to /login with encoded return_to', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.invitations.preview) {
        return jsonResponse({
          organization_name: 'Acme',
          role: 'member',
          requires_email: false,
          expired: false,
        });
      }
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderAcceptPage(`/invitations/accept?token=${TEST_TOKEN}`);

    expect(await screen.findByText('加入「Acme」')).toBeInTheDocument();
    expect(screen.getByText('不限邮箱（全登录方式通用）')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /前往登录并接受邀请/ }));

    expect(
      await screen.findByText(
        `login:/login?return_to=${encodeURIComponent(`/invitations/accept?token=${TEST_TOKEN}`)}`,
      ),
    ).toBeInTheDocument();
  });

  it('allows logged-in user (including Phone OTP) to accept and navigates into org', async () => {
    const user = userEvent.setup();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.invitations.preview) {
        return jsonResponse({
          organization_name: 'Acme Studio',
          role: 'admin',
          requires_email: false,
          expired: false,
        });
      }
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 9, email: '', name: '+86****8099' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [],
        });
      }
      if (url === ENDPOINTS.invitations.accept && init?.method === 'POST') {
        return jsonResponse({
          organization_id: 42,
          organization_name: 'Acme Studio',
          role: 'admin',
          already_member: false,
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderAcceptPage(`/invitations/accept?token=${TEST_TOKEN}`);

    expect(await screen.findByText('加入「Acme Studio」')).toBeInTheDocument();
    expect(screen.getByText('+86****8099')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /确认加入组织/ }));

    expect(await screen.findByText('links:/orgs/42/links')).toBeInTheDocument();
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        ENDPOINTS.invitations.accept,
        expect.objectContaining({
          method: 'POST',
          body: JSON.stringify({ token: TEST_TOKEN }),
        }),
      );
    });
  });

  it('shows email mismatch error and allows switching accounts via logout', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.invitations.preview) {
        return jsonResponse({
          organization_name: 'Acme',
          role: 'member',
          requires_email: true,
          masked_email: 'b***b@example.com',
          expired: false,
        });
      }
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 9, email: 'wrong@example.com', name: 'Wrong' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [],
        });
      }
      if (url === ENDPOINTS.invitations.accept && init?.method === 'POST') {
        return jsonResponse(
          {
            code: 'INVITATION_EMAIL_MISMATCH',
            message: 'invitation email does not match your verified account email',
          },
          403,
        );
      }
      if (url === ENDPOINTS.auth.logout && init?.method === 'POST') {
        return jsonResponse(null, 204);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderAcceptPage(`/invitations/accept?token=${TEST_TOKEN}`);

    expect(await screen.findByText(/需已验证邮箱 b\*\*\*b@example\.com/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /确认加入组织/ }));
    expect(
      await screen.findByText('当前账号的已验证邮箱与该邀请指定邮箱不一致'),
    ).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '切换其他账号' }));
    expect(
      await screen.findByText(
        `login:/login?return_to=${encodeURIComponent(`/invitations/accept?token=${TEST_TOKEN}`)}`,
      ),
    ).toBeInTheDocument();
  });

  it('renders already-accepted card when viewer already redeemed via OIDC login', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.invitations.preview) {
        return jsonResponse({
          organization_id: 88,
          organization_name: 'OIDC Org',
          role: 'member',
          requires_email: true,
          masked_email: 'a***e@example.com',
          expired: false,
          already_accepted_by_me: true,
        });
      }
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 3, email: 'alice@example.com', name: 'Alice' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [
            { id: 88, name: 'OIDC Org', role: 'member', link_usage: 0, link_quota: 1000 },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderAcceptPage(`/invitations/accept?token=${TEST_TOKEN}`);

    expect(await screen.findByText('已加入组织')).toBeInTheDocument();
    expect(screen.getByText('OIDC Org')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /进入工作台/ }));
    expect(await screen.findByText('links:/orgs/88/links')).toBeInTheDocument();
  });

  it('clears stale /me state and switches to login prompt when accept returns 401 or background /me refetch returns 401', async () => {
    const user = userEvent.setup();
    let sessionAlive = true;

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.invitations.preview) {
        return jsonResponse({
          organization_name: 'Acme',
          role: 'member',
          requires_email: false,
          expired: false,
        });
      }
      if (url === ENDPOINTS.auth.me) {
        if (sessionAlive) {
          return jsonResponse({
            user: { id: 9, email: 'alice@example.com', name: 'Alice' },
            expires_at: '2026-12-01T00:00:00Z',
            organizations: [],
          });
        }
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      if (url === ENDPOINTS.invitations.accept && init?.method === 'POST') {
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const first = renderAcceptPage(`/invitations/accept?token=${TEST_TOKEN}`);
    expect(await screen.findByRole('button', { name: /确认加入组织/ })).toBeInTheDocument();

    // 会话已失效后点击确认加入 -> 401 必须移除旧 /me 缓存并切到未登录态。
    sessionAlive = false;
    await user.click(screen.getByRole('button', { name: /确认加入组织/ }));

    expect(await screen.findByRole('button', { name: /前往登录并接受邀请/ })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /确认加入组织/ })).not.toBeInTheDocument();
    first.unmount();

    // 背景刷新 /me 返回 401（TanStack Query v5 仍保留旧 data）也必须立即视为未登录态。
    sessionAlive = true;
    const second = renderAcceptPage(`/invitations/accept?token=${TEST_TOKEN}`);
    expect(await screen.findByRole('button', { name: /确认加入组织/ })).toBeInTheDocument();

    sessionAlive = false;
    await act(async () => {
      await second.queryClient.invalidateQueries({ queryKey: authKeys.me });
    });

    expect(await screen.findByRole('button', { name: /前往登录并接受邀请/ })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /确认加入组织/ })).not.toBeInTheDocument();
  });
});
