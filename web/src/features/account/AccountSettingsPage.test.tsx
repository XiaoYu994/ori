import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { TooltipProvider } from '@/components/ui/tooltip';
import { ENDPOINTS } from '@/lib/endpoints';
import { setUnauthorizedHandler } from '@/lib/api-client';
import { jsonResponse } from '@/test/test-utils';
import { AccountSettingsPage } from './AccountSettingsPage';
import { externalNavigation } from './api';

function renderAccountSettings(initialEntry = '/settings/account') {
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
            <Route path="/settings/account" element={<AccountSettingsPage />} />
            <Route path="/orgs/:orgId/links" element={<div>links page</div>} />
            <Route path="/onboarding" element={<div>onboarding page</div>} />
            <Route path="/login" element={<div>login page</div>} />
          </Routes>
        </MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

const fullCapabilities = {
  auth_methods: [
    {
      id: 'oidc',
      kind: 'redirect',
      login_url: '/api/v1/auth/oidc/login',
      link_url: '/api/v1/auth/oidc/link',
    },
    {
      id: 'github',
      kind: 'redirect',
      login_url: '/api/v1/auth/github/login',
      link_url: '/api/v1/auth/github/link',
    },
    {
      id: 'email',
      kind: 'email_otp',
      send_code_url: '/api/v1/auth/email/send-code',
      verify_code_url: '/api/v1/auth/email/verify',
      bind_url: '/api/v1/auth/email/bind',
    },
    {
      id: 'phone',
      kind: 'phone_otp',
      send_code_url: '/api/v1/auth/phone/send-code',
      verify_code_url: '/api/v1/auth/phone/verify',
      bind_url: '/api/v1/auth/phone/bind',
    },
  ],
  features: { analytics: true, webhooks: false, risk_scan: false, email: false },
};

describe('AccountSettingsPage', () => {
  afterEach(() => {
    localStorage.clear();
    vi.restoreAllMocks();
  });

  it('disables unlinking the final remaining identity and allows updating profile name', async () => {
    const user = userEvent.setup();
    let userName = 'Alice';

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 7, email: 'alice@example.com', name: userName },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [{ id: 1, name: 'Acme', role: 'owner', link_usage: 0, link_quota: 1000 }],
        });
      }
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(fullCapabilities);
      }
      if (url === ENDPOINTS.account.identities) {
        return jsonResponse({
          items: [
            {
              id: 10,
              provider: 'oidc',
              issuer: 'https://dex.local',
              label: 'alice@example.com',
              email: 'alice@example.com',
              email_verified: true,
              created_at: '2026-11-28T00:00:00Z',
            },
          ],
        });
      }
      if (url === ENDPOINTS.account.sessions) {
        return jsonResponse({
          items: [
            {
              id: 201,
              device: 'desktop',
              os: 'macos',
              browser: 'chrome',
              last_ip: '203.0.113.10',
              current: true,
              created_at: '2026-11-28T00:00:00Z',
              last_seen_at: '2026-11-28T01:00:00Z',
              expires_at: '2026-12-05T00:00:00Z',
            },
          ],
        });
      }
      if (url === ENDPOINTS.account.profile && init?.method === 'PATCH') {
        const body = JSON.parse(String(init.body)) as { name: string };
        userName = body.name;
        return jsonResponse({ user: { id: 7, email: 'alice@example.com', name: userName } });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderAccountSettings();

    const nameInput = await screen.findByLabelText('展示昵称');
    expect(nameInput).toHaveValue('Alice');

    const unlinkBtn = await screen.findByRole('button', {
      name: /解绑 单点登录（SSO） alice@example.com/,
    });
    expect(unlinkBtn).toBeDisabled();
    expect(screen.getByText(/当前仅剩 1 种登录方式/)).toBeInTheDocument();

    expect(screen.getByRole('button', { name: '下线其他所有设备' })).toBeDisabled();
    expect(screen.getByText('当前设备')).toBeInTheDocument();

    await user.clear(nameInput);
    await user.type(nameInput, 'Alice Updated');
    await user.click(screen.getByRole('button', { name: '保存昵称' }));

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        ENDPOINTS.account.profile,
        expect.objectContaining({
          method: 'PATCH',
          body: JSON.stringify({ name: 'Alice Updated' }),
        }),
      );
    });
  });

  it('handles email OTP binding dialog, conflict error, OAuth link redirect, unlinking and session revocation', async () => {
    const user = userEvent.setup();
    const assignSpy = vi.spyOn(externalNavigation, 'assign').mockImplementation(() => {});

    let identities = [
      {
        id: 1,
        provider: 'oidc',
        issuer: 'https://dex.local',
        label: 'alice@example.com',
        email: 'alice@example.com',
        email_verified: true,
        created_at: '2026-11-28T00:00:00Z',
      },
      {
        id: 2,
        provider: 'phone',
        issuer: 'urn:ori:phone',
        label: '+86****8000',
        email: '',
        email_verified: false,
        created_at: '2026-11-28T00:10:00Z',
      },
    ];
    let sessions = [
      {
        id: 501,
        device: 'desktop',
        os: 'macos',
        browser: 'chrome',
        last_ip: '203.0.113.10',
        current: true,
        created_at: '2026-11-28T00:00:00Z',
        last_seen_at: '2026-11-28T02:00:00Z',
        expires_at: '2026-12-05T00:00:00Z',
      },
      {
        id: 502,
        device: 'mobile',
        os: 'ios',
        browser: 'wechat',
        last_ip: '198.51.100.22',
        current: false,
        created_at: '2026-11-28T00:00:00Z',
        last_seen_at: '2026-11-28T01:30:00Z',
        expires_at: '2026-12-05T00:00:00Z',
      },
      {
        id: 503,
        device: 'other',
        os: 'other',
        browser: 'cli',
        last_ip: '198.51.100.33',
        current: false,
        created_at: '2026-11-28T00:00:00Z',
        last_seen_at: '2026-11-28T01:00:00Z',
        expires_at: '2026-12-05T00:00:00Z',
      },
    ];
    let rejectEmailConflict = true;

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 7, email: 'alice@example.com', name: 'Alice' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [],
        });
      }
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(fullCapabilities);
      }
      if (url === ENDPOINTS.account.identities && (!init?.method || init.method === 'GET')) {
        return jsonResponse({ items: identities });
      }
      if (url === ENDPOINTS.account.sessions && (!init?.method || init.method === 'GET')) {
        return jsonResponse({ items: sessions });
      }
      if (url === '/api/v1/auth/email/send-code' && init?.method === 'POST') {
        return jsonResponse({ expires_in: 300, cooldown_seconds: 60 });
      }
      if (url === '/api/v1/auth/email/bind' && init?.method === 'POST') {
        if (rejectEmailConflict) {
          rejectEmailConflict = false;
          return jsonResponse(
            {
              code: 'IDENTITY_ALREADY_BOUND',
              message: 'identity already bound to another account',
            },
            409,
          );
        }
        const added = {
          id: 3,
          provider: 'email',
          issuer: 'urn:ori:email',
          label: 'backup@example.com',
          email: 'backup@example.com',
          email_verified: true,
          created_at: '2026-11-28T02:00:00Z',
        };
        identities = [...identities, added];
        return jsonResponse({ identity: added, already_bound: false });
      }
      if (url === ENDPOINTS.account.identityDetail(2) && init?.method === 'DELETE') {
        identities = identities.filter((i) => i.id !== 2);
        return jsonResponse(null, 204);
      }
      if (url === '/api/v1/auth/github/link' && init?.method === 'POST') {
        return jsonResponse({ authorize_url: 'https://github.com/login/oauth/authorize?state=s1' });
      }
      if (url === ENDPOINTS.account.sessionDetail(502) && init?.method === 'DELETE') {
        sessions = sessions.filter((s) => s.id !== 502);
        return jsonResponse(null, 204);
      }
      if (url === ENDPOINTS.account.sessions && init?.method === 'DELETE') {
        const count = sessions.filter((s) => !s.current).length;
        sessions = sessions.filter((s) => s.current);
        return jsonResponse({ revoked_count: count });
      }
      throw new Error(`unexpected fetch: ${init?.method ?? 'GET'} ${url}`);
    });

    renderAccountSettings(
      '/settings/account?bind_status=error&bind_error=conflict&provider=github',
    );

    // 1. OAuth 回调错误横幅正常展示中文提示。
    expect(
      await screen.findByText(/该 GitHub 账号已绑定到平台内的其他账号，不能重复绑定或自动合并/),
    ).toBeInTheDocument();

    // 2. 邮箱验证码绑定先遭遇 409 冲突，重试后成功绑定并刷新身份列表。
    await user.click(await screen.findByRole('button', { name: /绑定邮箱验证码/ }));
    const dialog = await screen.findByRole('dialog');
    await user.type(within(dialog).getByLabelText('邮箱地址'), 'backup@example.com');
    await user.click(within(dialog).getByRole('button', { name: '获取验证码' }));
    await waitFor(() => {
      expect(within(dialog).getByLabelText('邮箱验证码')).toHaveFocus();
    });
    await user.type(within(dialog).getByLabelText('邮箱验证码'), '123456');
    await user.click(within(dialog).getByRole('button', { name: '确认绑定邮箱' }));

    expect(
      await within(dialog).findByText('该登录方式已绑定到平台内的其他账号，不能重复绑定或自动合并'),
    ).toBeInTheDocument();

    await user.click(within(dialog).getByRole('button', { name: '确认绑定邮箱' }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    });
    expect(await screen.findByText('backup@example.com')).toBeInTheDocument();

    // 3. 解绑手机身份通过 ConfirmDialog 二次确认后从列表移除。
    await user.click(screen.getByRole('button', { name: /解绑 手机短信 \+86\*{4}8000/ }));
    const unlinkConfirm = await screen.findByRole('alertdialog');
    await user.click(within(unlinkConfirm).getByRole('button', { name: '确认解绑' }));
    await waitFor(() => {
      expect(screen.queryByText('+86****8000')).not.toBeInTheDocument();
    });

    // 4. 已绑定的 OIDC 不再显示重复绑定按钮；点击未绑定的 GitHub 触发 POST /link 并跳转外部授权页。
    expect(screen.queryByRole('button', { name: /绑定 单点登录（SSO）/ })).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /绑定 GitHub/ }));
    await waitFor(() => {
      expect(assignSpy).toHaveBeenCalledWith('https://github.com/login/oauth/authorize?state=s1');
    });

    // 5. 踢出单个会话 #502 与下线其他所有设备。
    await user.click(screen.getByRole('button', { name: '踢出会话 #502' }));
    const kickConfirm = await screen.findByRole('alertdialog');
    await user.click(within(kickConfirm).getByRole('button', { name: '确认下线' }));
    await waitFor(() => {
      expect(screen.queryByRole('button', { name: '踢出会话 #502' })).not.toBeInTheDocument();
    });

    await user.click(screen.getByRole('button', { name: '下线其他所有设备' }));
    const kickAllConfirm = await screen.findByRole('alertdialog');
    await user.click(within(kickAllConfirm).getByRole('button', { name: '全部下线' }));
    await waitFor(() => {
      expect(screen.queryByRole('button', { name: '踢出会话 #503' })).not.toBeInTheDocument();
    });
  });

  it('shows retryable ErrorAlert with request ID when identities API returns 500', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 7, email: 'alice@example.com', name: 'Alice' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [],
        });
      }
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(fullCapabilities);
      }
      if (url === ENDPOINTS.account.identities) {
        return new Response(JSON.stringify({ code: 'INTERNAL_ERROR', message: 'internal error' }), {
          status: 500,
          headers: {
            'Content-Type': 'application/json',
            'X-Request-ID': 'req-acc-500',
          },
        });
      }
      if (url === ENDPOINTS.account.sessions) {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderAccountSettings();

    expect(await screen.findByText(/加载已绑定登录方式失败/)).toBeInTheDocument();
    expect(screen.getByText(/req-acc-500/)).toBeInTheDocument();
  });

  it('keeps user logged in on 401 OTP_INVALID during bind while honoring genuine 401 UNAUTHORIZED', async () => {
    const user = userEvent.setup();
    const unauthorizedSpy = vi.fn();
    setUnauthorizedHandler(unauthorizedSpy);

    let bindAttempt = 0;
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 7, email: 'alice@example.com', name: 'Alice' },
          expires_at: '2026-12-01T00:00:00Z',
          organizations: [],
        });
      }
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(fullCapabilities);
      }
      if (url === ENDPOINTS.account.identities || url === ENDPOINTS.account.sessions) {
        return jsonResponse({ items: [] });
      }
      if (url === '/api/v1/auth/email/send-code' && init?.method === 'POST') {
        return jsonResponse({ expires_in: 300, cooldown_seconds: 60 });
      }
      if (url === '/api/v1/auth/email/bind' && init?.method === 'POST') {
        bindAttempt += 1;
        if (bindAttempt === 1) {
          return jsonResponse({ code: 'OTP_INVALID', message: 'invalid otp code' }, 401);
        }
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    try {
      renderAccountSettings();
      await user.click(await screen.findByRole('button', { name: /绑定邮箱验证码/ }));
      const dialog = await screen.findByRole('dialog');
      await user.type(within(dialog).getByLabelText('邮箱地址'), 'alt@example.com');
      await user.click(within(dialog).getByRole('button', { name: '获取验证码' }));
      await user.type(within(dialog).getByLabelText('邮箱验证码'), '000000');
      await user.click(within(dialog).getByRole('button', { name: '确认绑定邮箱' }));

      expect(await within(dialog).findByRole('alert')).toBeInTheDocument();
      expect(unauthorizedSpy).not.toHaveBeenCalled();

      await user.click(within(dialog).getByRole('button', { name: '确认绑定邮箱' }));
      await waitFor(() => {
        expect(unauthorizedSpy).toHaveBeenCalledTimes(1);
      });
    } finally {
      setUnauthorizedHandler(null);
    }
  });

  it('hides bind GitHub button when GitHub is already bound and restores it after unlinking', async () => {
    const user = userEvent.setup();
    let identities = [
      {
        id: 11,
        provider: 'github',
        issuer: 'https://github.com',
        label: 'octocat',
        email: 'octocat@example.com',
        email_verified: true,
        created_at: '2026-12-01T00:00:00Z',
      },
      {
        id: 12,
        provider: 'email',
        issuer: 'urn:ori:email',
        label: 'octocat@example.com',
        email: 'octocat@example.com',
        email_verified: true,
        created_at: '2026-12-01T00:05:00Z',
      },
    ];

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.auth.me) {
        return jsonResponse({
          user: { id: 7, email: 'octocat@example.com', name: 'Octocat' },
          expires_at: '2026-12-10T00:00:00Z',
          organizations: [],
        });
      }
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [
            {
              id: 'github',
              kind: 'redirect',
              login_url: '/api/v1/auth/github/login',
              link_url: '/api/v1/auth/github/link',
            },
          ],
          features: { analytics: true, webhooks: false, risk_scan: false, email: false },
        });
      }
      if (url === ENDPOINTS.account.identities && (!init?.method || init.method === 'GET')) {
        return jsonResponse({ items: identities });
      }
      if (url === ENDPOINTS.account.identityDetail(11) && init?.method === 'DELETE') {
        identities = identities.filter((i) => i.id !== 11);
        return jsonResponse(null, 204);
      }
      if (url === ENDPOINTS.account.sessions) {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${init?.method ?? 'GET'} ${url}`);
    });

    renderAccountSettings();

    expect(await screen.findByText('octocat')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /绑定 GitHub/ })).not.toBeInTheDocument();
    expect(screen.getByText('当前可用登录方式均已绑定')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /解绑 GitHub octocat/ }));
    const confirm = await screen.findByRole('alertdialog');
    await user.click(within(confirm).getByRole('button', { name: '确认解绑' }));

    expect(await screen.findByRole('button', { name: /绑定 GitHub/ })).toBeInTheDocument();
  });
});
