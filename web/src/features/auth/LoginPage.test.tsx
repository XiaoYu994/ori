import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { jsonResponse } from '@/test/test-utils';
import type { AuthMethodDescriptor } from './api';
import { LoginPage } from './LoginPage';
import { sanitizeReturnTo } from './return-to';

describe('sanitizeReturnTo', () => {
  it('accepts safe relative console routes within 256 UTF-8 bytes', () => {
    expect(sanitizeReturnTo('/orgs/1/links?sort=clicks')).toBe('/orgs/1/links?sort=clicks');
    expect(sanitizeReturnTo('/onboarding')).toBe('/onboarding');
    expect(sanitizeReturnTo('/')).toBe('/');
    expect(sanitizeReturnTo('/orgs/1/%E4%B8%AD')).toBe('/orgs/1/%E4%B8%AD');
    const exact256 = '/' + 'a'.repeat(255);
    expect(sanitizeReturnTo(exact256)).toBe(exact256);
  });

  it('rejects open redirects, traversal, login self-loops, hash traps, percent bypasses, and over-256-byte paths', () => {
    expect(sanitizeReturnTo(null)).toBe('/');
    expect(sanitizeReturnTo('https://evil.example')).toBe('/');
    expect(sanitizeReturnTo('//evil.example')).toBe('/');
    expect(sanitizeReturnTo('/\\evil.example')).toBe('/');
    expect(sanitizeReturnTo('/orgs\n/1')).toBe('/');
    expect(sanitizeReturnTo('/orgs/1#frag')).toBe('/');
    expect(sanitizeReturnTo('/x/../api/v1/me')).toBe('/');
    expect(sanitizeReturnTo('/x/../r/AbC123xy')).toBe('/');
    expect(sanitizeReturnTo('/api/v1/auth/logout')).toBe('/');
    expect(sanitizeReturnTo('/API/v1/me')).toBe('/');
    expect(sanitizeReturnTo('/api#foo')).toBe('/');
    expect(sanitizeReturnTo('/r/AbC123xy')).toBe('/');
    expect(sanitizeReturnTo('/R/AbC123xy')).toBe('/');
    expect(sanitizeReturnTo('/%72/AbC123xy')).toBe('/');
    expect(sanitizeReturnTo('/%2e%2e/api/v1/me')).toBe('/');
    expect(sanitizeReturnTo('/%2f/evil.example')).toBe('/');
    expect(sanitizeReturnTo('/r#bar')).toBe('/');
    expect(sanitizeReturnTo('/login')).toBe('/');
    expect(sanitizeReturnTo('/Login?next=1')).toBe('/');
    expect(sanitizeReturnTo('/login?return_to=/orgs/1')).toBe('/');
    expect(sanitizeReturnTo('/x/../login')).toBe('/');
    expect(sanitizeReturnTo('/' + 'a'.repeat(256))).toBe('/');
    expect(sanitizeReturnTo('/orgs/1/links?q=' + '中'.repeat(85))).toBe('/');
  });
});

describe('LoginPage', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  function renderLoginPage(authMethods: AuthMethodDescriptor[], initialEntry = '/login') {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/me') {
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: authMethods,
          features: { analytics: true, webhooks: false, risk_scan: true, email: false },
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter initialEntries={[initialEntry]}>
          <Routes>
            <Route path="/login" element={<LoginPage />} />
            <Route path="/orgs/1/links" element={<div>links destination</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );
  }

  it('renders redirect auth methods dynamically from /api/v1/capabilities', async () => {
    renderLoginPage(
      [
        { id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' },
        { id: 'github', kind: 'redirect', login_url: '/api/v1/auth/github/login' },
      ],
      '/login?return_to=/orgs/1/links',
    );

    const oidcLink = await screen.findByRole('link', { name: /使用单点登录（SSO）/ });
    expect(oidcLink).toHaveAttribute(
      'href',
      '/api/v1/auth/oidc/login?return_to=%2Forgs%2F1%2Flinks',
    );
    const ghLink = screen.getByRole('link', { name: /使用 GitHub 账号登录/ });
    expect(ghLink).toHaveAttribute(
      'href',
      '/api/v1/auth/github/login?return_to=%2Forgs%2F1%2Flinks',
    );
  });

  it('completes phone OTP flow with dial code normalization and focus handoff', async () => {
    const user = userEvent.setup();
    let authed = false;
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/me') {
        if (authed) {
          return jsonResponse({
            user: { id: 9, email: '', name: '+86****8000' },
            expires_at: '2026-12-01T00:00:00Z',
            organizations: [],
          });
        }
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [
            {
              id: 'phone',
              kind: 'phone_otp',
              send_code_url: '/api/v1/auth/phone/send-code',
              verify_code_url: '/api/v1/auth/phone/verify',
            },
          ],
          features: { analytics: true, webhooks: false, risk_scan: true, email: false },
        });
      }
      if (url === '/api/v1/auth/phone/send-code' && init?.method === 'POST') {
        return jsonResponse({ expires_in: 300, cooldown_seconds: 60 });
      }
      if (url === '/api/v1/auth/phone/verify' && init?.method === 'POST') {
        authed = true;
        return jsonResponse({
          user: { id: 9, email: '', name: '+86****8000' },
          expires_at: '2026-12-01T00:00:00Z',
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter initialEntries={['/login?return_to=/orgs/1/links']}>
          <Routes>
            <Route path="/login" element={<LoginPage />} />
            <Route path="/orgs/1/links" element={<div>links destination</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );

    const sendBtn = await screen.findByRole('button', { name: '获取验证码' });
    expect(sendBtn).toBeDisabled();
    expect(screen.queryByLabelText('短信验证码')).not.toBeInTheDocument();

    const phoneInput = screen.getByLabelText('手机号');
    await user.type(phoneInput, '13800138000');
    expect(sendBtn).toBeEnabled();
    await user.click(sendBtn);

    expect(await screen.findByRole('button', { name: /60s 后重试/ })).toBeDisabled();
    expect(screen.getByText('约 5 分钟内有效')).toBeInTheDocument();
    expect(screen.getByText('+8613800138000')).toBeInTheDocument();

    const codeInput = screen.getByLabelText('短信验证码');
    expect(codeInput).toHaveFocus();
    const submitBtn = screen.getByRole('button', { name: /验证并登录/ });
    expect(submitBtn).toBeDisabled();
    await user.type(codeInput, '123456');
    expect(submitBtn).toBeEnabled();
    await user.click(submitBtn);

    expect(await screen.findByText('links destination')).toBeInTheDocument();
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/auth/phone/verify',
        expect.objectContaining({
          method: 'POST',
          body: JSON.stringify({ phone: '+8613800138000', code: '123456' }),
        }),
      );
    });
  });

  it('shows unsupported notice instead of empty warning for unknown auth methods', async () => {
    renderLoginPage([{ id: 'passkey', kind: 'webauthn' }]);

    expect(await screen.findByText(/以下登录方式暂不支持在当前网页直接使用/)).toBeInTheDocument();
    expect(screen.getByText('passkey')).toBeInTheDocument();
    expect(screen.queryByText(/暂未开放任何登录方式/)).not.toBeInTheDocument();
  });

  it('shows muted footnote below login buttons when mixed with unknown auth methods', async () => {
    renderLoginPage([
      { id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' },
      { id: 'passkey', kind: 'webauthn' },
    ]);

    expect(await screen.findByRole('link', { name: /使用单点登录（SSO）/ })).toBeInTheDocument();
    expect(screen.getByText(/另有暂不支持在当前网页直接使用的登录方式/)).toBeInTheDocument();
    expect(screen.getByText('passkey')).toBeInTheDocument();
    expect(screen.queryByText(/以下登录方式暂不支持在当前网页直接使用/)).not.toBeInTheDocument();
  });

  it('shows invitation return hint when redirecting back to /invitations/accept', async () => {
    renderLoginPage(
      [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
      '/login?return_to=%2Finvitations%2Faccept%3Ftoken%3Dorii_abc',
    );

    expect(await screen.findByText('登录后将自动返回继续处理你的组织邀请。')).toBeInTheDocument();
  });

  it('completes email OTP flow with focus handoff', async () => {
    const user = userEvent.setup();
    let authed = false;
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/me') {
        if (authed) {
          return jsonResponse({
            user: { id: 12, email: 'alice@example.com', name: '' },
            expires_at: '2026-12-01T00:00:00Z',
            organizations: [],
          });
        }
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [
            {
              id: 'email',
              kind: 'email_otp',
              send_code_url: '/api/v1/auth/email/send-code',
              verify_code_url: '/api/v1/auth/email/verify',
            },
          ],
          features: { analytics: true, webhooks: false, risk_scan: true, email: true },
        });
      }
      if (url === '/api/v1/auth/email/send-code' && init?.method === 'POST') {
        return jsonResponse({ expires_in: 300, cooldown_seconds: 60 });
      }
      if (url === '/api/v1/auth/email/verify' && init?.method === 'POST') {
        authed = true;
        return jsonResponse({
          user: { id: 12, email: 'alice@example.com', name: '' },
          expires_at: '2026-12-01T00:00:00Z',
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter initialEntries={['/login?return_to=/orgs/1/links']}>
          <Routes>
            <Route path="/login" element={<LoginPage />} />
            <Route path="/orgs/1/links" element={<div>links destination</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );

    const sendBtn = await screen.findByRole('button', { name: '获取验证码' });
    expect(sendBtn).toBeDisabled();
    expect(screen.queryByLabelText('邮箱验证码')).not.toBeInTheDocument();

    await user.type(screen.getByLabelText('邮箱地址'), '  Alice@Example.COM ');
    expect(sendBtn).toBeEnabled();
    await user.click(sendBtn);

    expect(await screen.findByRole('button', { name: /60s 后重试/ })).toBeDisabled();
    expect(screen.getByText('约 5 分钟内有效')).toBeInTheDocument();
    expect(screen.getByText('alice@example.com')).toBeInTheDocument();

    const codeInput = screen.getByLabelText('邮箱验证码');
    expect(codeInput).toHaveFocus();
    const submitBtn = screen.getByRole('button', { name: /验证并登录/ });
    expect(submitBtn).toBeDisabled();
    await user.type(codeInput, '654321');
    expect(submitBtn).toBeEnabled();
    await user.click(submitBtn);

    expect(await screen.findByText('links destination')).toBeInTheDocument();
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/auth/email/verify',
        expect.objectContaining({
          method: 'POST',
          body: JSON.stringify({ email: 'alice@example.com', code: '654321' }),
        }),
      );
    });
  });

  it('switches between email OTP and phone OTP when both are enabled', async () => {
    const user = userEvent.setup();
    renderLoginPage([
      {
        id: 'email',
        kind: 'email_otp',
        send_code_url: '/api/v1/auth/email/send-code',
        verify_code_url: '/api/v1/auth/email/verify',
      },
      {
        id: 'phone',
        kind: 'phone_otp',
        send_code_url: '/api/v1/auth/phone/send-code',
        verify_code_url: '/api/v1/auth/phone/verify',
      },
    ]);

    expect(await screen.findByLabelText('邮箱地址')).toBeInTheDocument();
    expect(screen.queryByLabelText('手机号')).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '手机验证码' }));
    expect(screen.getByLabelText('手机号')).toBeInTheDocument();
    expect(screen.queryByLabelText('邮箱地址')).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '邮箱验证码' }));
    expect(screen.getByLabelText('邮箱地址')).toBeInTheDocument();
  });

  it('shows retryable ErrorAlert with request ID when /api/v1/capabilities returns 500', async () => {
    const user = userEvent.setup();
    let fail = true;
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/me') {
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      if (url === '/api/v1/capabilities') {
        if (fail) {
          return new Response(
            JSON.stringify({ code: 'INTERNAL_ERROR', message: 'internal error' }),
            {
              status: 500,
              headers: {
                'Content-Type': 'application/json',
                'X-Request-ID': 'req-cap-500',
              },
            },
          );
        }
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: false, risk_scan: true, email: false },
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter initialEntries={['/login']}>
          <Routes>
            <Route path="/login" element={<LoginPage />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );

    expect(await screen.findByText(/无法获取登录方式/)).toBeInTheDocument();
    expect(screen.getByText(/req-cap-500/)).toBeInTheDocument();

    fail = false;
    await user.click(screen.getByRole('button', { name: '重试' }));
    expect(await screen.findByRole('link', { name: /使用单点登录（SSO）/ })).toBeInTheDocument();
  });

  it('uses compact side-by-side redirect labels when paired with OTP methods', async () => {
    renderLoginPage(
      [
        { id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' },
        { id: 'github', kind: 'redirect', login_url: '/api/v1/auth/github/login' },
        {
          id: 'email',
          kind: 'email_otp',
          send_code_url: '/api/v1/auth/email/send-code',
          verify_code_url: '/api/v1/auth/email/verify',
        },
      ],
      '/login?return_to=/orgs/1/links',
    );

    expect(await screen.findByLabelText('邮箱地址')).toBeInTheDocument();
    expect(screen.getByText('或通过第三方账号继续')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: '单点登录 SSO' })).toHaveAttribute(
      'href',
      '/api/v1/auth/oidc/login?return_to=%2Forgs%2F1%2Flinks',
    );
    expect(screen.getByRole('link', { name: 'GitHub' })).toHaveAttribute(
      'href',
      '/api/v1/auth/github/login?return_to=%2Forgs%2F1%2Flinks',
    );
  });

  it('allows changing email after send without carrying cooldown to a different recipient', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/me') {
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [
            {
              id: 'email',
              kind: 'email_otp',
              send_code_url: '/api/v1/auth/email/send-code',
              verify_code_url: '/api/v1/auth/email/verify',
            },
          ],
          features: { analytics: true, webhooks: false, risk_scan: true, email: true },
        });
      }
      if (url === '/api/v1/auth/email/send-code' && init?.method === 'POST') {
        return jsonResponse({ expires_in: 300, cooldown_seconds: 60 });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter initialEntries={['/login']}>
          <Routes>
            <Route path="/login" element={<LoginPage />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );

    await user.type(await screen.findByLabelText('邮箱地址'), 'alice@example.com');
    await user.click(screen.getByRole('button', { name: '获取验证码' }));
    expect(await screen.findByLabelText('邮箱验证码')).toBeInTheDocument();

    // 返回第一步：对同一邮箱仍保持冷却且可直接回到验证码填写步骤
    await user.click(screen.getByRole('button', { name: '更换' }));
    expect(screen.getByRole('button', { name: /60s 后重试/ })).toBeDisabled();
    expect(screen.getByRole('button', { name: '已有验证码？直接填写' })).toBeInTheDocument();

    // 修改为新邮箱后立即解除冷却，不再展示原邮箱的「直接填写」入口
    const emailInput = screen.getByLabelText('邮箱地址');
    await user.clear(emailInput);
    await user.type(emailInput, 'bob@example.com');
    expect(screen.getByRole('button', { name: '获取验证码' })).toBeEnabled();
    expect(screen.queryByRole('button', { name: '已有验证码？直接填写' })).not.toBeInTheDocument();
  });

  it('shows empty config warning when backend enables no auth methods', async () => {
    renderLoginPage([]);

    expect(
      await screen.findByText('暂未开放任何登录方式，请联系工作台管理员检查登录配置。'),
    ).toBeInTheDocument();
  });

  it('displays auth_error banner while cleaning URL params without dropping return_to, and validates malformed email on submit', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/me') {
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [
            { id: 'github', kind: 'redirect', login_url: '/api/v1/auth/github/login' },
            {
              id: 'email',
              kind: 'email_otp',
              send_code_url: '/api/v1/auth/email/send-code',
              verify_code_url: '/api/v1/auth/email/verify',
            },
          ],
          features: { analytics: true, webhooks: false, risk_scan: true, email: true },
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    function LocationProbe() {
      const loc = useLocation();
      return <div data-testid="loc-search">{loc.search}</div>;
    }

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter
          initialEntries={[
            '/login?auth_error=cancelled&provider=github&return_to=%2Forgs%2F1%2Flinks',
          ]}
        >
          <Routes>
            <Route
              path="/login"
              element={
                <>
                  <LoginPage />
                  <LocationProbe />
                </>
              }
            />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );

    expect(await screen.findByText('已取消 GitHub 登录授权。')).toBeInTheDocument();
    await waitFor(() => {
      expect(screen.getByTestId('loc-search')).toHaveTextContent('?return_to=%2Forgs%2F1%2Flinks');
    });

    await user.type(await screen.findByLabelText('邮箱地址'), 'not-an-email');
    await user.click(screen.getByRole('button', { name: '获取验证码' }));
    expect(await screen.findByText('请输入格式正确的邮箱地址')).toBeInTheDocument();
  });

  it('does not render demo login card when auth.demo is false', async () => {
    renderLoginPage([{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }]);

    await screen.findByRole('link', { name: /使用单点登录（SSO）/ });
    expect(screen.queryByRole('region', { name: '体验演示账号' })).not.toBeInTheDocument();
  });

  it('renders demo persona buttons when auth.demo is true and signs in via POST /api/v1/auth/demo/login', async () => {
    const user = userEvent.setup();
    let authed = false;
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/me') {
        if (authed) {
          return jsonResponse({
            user: { id: 1, email: 'demo-admin@ori.local', name: '陈墨 (Admin)' },
            expires_at: '2026-12-03T00:00:00Z',
            organizations: [],
          });
        }
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'demo', kind: 'demo', login_url: '/api/v1/auth/demo/login' }],
          features: {
            analytics: true,
            webhooks: true,
            risk_scan: true,
            email: false,
            events: false,
          },
          auth: {
            demo: true,
            demo_personas: [
              {
                role: 'owner',
                email: 'demo-owner@ori.local',
                name: '林折羽 (Owner)',
                description: '全部组织管理权限',
              },
              {
                role: 'admin',
                email: 'demo-admin@ori.local',
                name: '陈墨 (Admin)',
                description: '成员与密钥管理',
              },
              {
                role: 'member',
                email: 'demo-member@ori.local',
                name: '苏青 (Member)',
                description: '日常短链与标签管理',
              },
            ],
          },
        });
      }
      if (url === '/api/v1/auth/demo/login' && init?.method === 'POST') {
        authed = true;
        return jsonResponse({
          user: { id: 2, email: 'demo-admin@ori.local', name: '陈墨 (Admin)' },
          expires_at: '2026-12-03T00:00:00Z',
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter initialEntries={['/login?return_to=/orgs/1/links']}>
          <Routes>
            <Route path="/login" element={<LoginPage />} />
            <Route path="/orgs/1/links" element={<div>links destination</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );

    const demoRegion = await screen.findByRole('region', { name: '体验演示账号' });
    expect(demoRegion).toBeInTheDocument();
    expect(screen.queryByText(/暂不支持/)).not.toBeInTheDocument();

    const adminRadio = screen.getByRole('radio', { name: /管理员.*陈墨/ });
    expect(adminRadio).not.toHaveTextContent('(Admin)');
    await user.click(adminRadio);
    await user.click(screen.getByRole('button', { name: '以「陈墨 · 管理员」进入工作台' }));

    await waitFor(() => {
      expect(screen.getByText('links destination')).toBeInTheDocument();
    });

    const demoCalls = fetchSpy.mock.calls.filter(([u]) => String(u) === '/api/v1/auth/demo/login');
    expect(demoCalls).toHaveLength(1);
    expect(JSON.parse(String(demoCalls[0]?.[1]?.body))).toEqual({ role: 'admin' });
  });

  it('uses tabbed showcase layout in invite_only + demo mode and keeps account login one click away', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/me') {
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [
            { id: 'github', kind: 'redirect', login_url: '/api/v1/auth/github/login' },
            {
              id: 'email',
              kind: 'email_otp',
              send_code_url: '/api/v1/auth/email/send-code',
              verify_code_url: '/api/v1/auth/email/verify',
            },
            { id: 'demo', kind: 'demo', login_url: '/api/v1/auth/demo/login' },
          ],
          features: { analytics: true, webhooks: true, risk_scan: true, email: true, events: true },
          auth: {
            demo: true,
            registration_mode: 'invite_only',
            allow_org_create: false,
            demo_allowed_hosts: ['go.dev', 'github.com'],
          },
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter initialEntries={['/login']}>
          <Routes>
            <Route path="/login" element={<LoginPage />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );

    // 默认停留在「在线演示」Tab，左侧展示产品亮点，不把邮箱/GitHub 表单混在同一张卡里。
    expect(await screen.findByText('多层异步安全风控')).toBeInTheDocument();
    expect(
      screen.getByRole('button', { name: '以「林折羽 · 所有者」进入工作台' }),
    ).toBeInTheDocument();
    expect(screen.queryByLabelText('邮箱地址')).not.toBeInTheDocument();

    // 切到「账号登录」Tab 后正常展示邮箱验证码与 GitHub 入口。
    await user.click(screen.getByRole('button', { name: '账号登录' }));
    expect(screen.getByLabelText('邮箱地址')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /使用 GitHub 账号登录/ })).toBeInTheDocument();
    expect(screen.queryByRole('region', { name: '体验演示账号' })).not.toBeInTheDocument();
  });

  it('shows invite-only notice, registration_closed banner, and passes invite_token to email OTP', async () => {
    const user = userEvent.setup();
    const token = `orii_${'ab'.repeat(32)}`;
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/me') {
        return jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401);
      }
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [
            {
              id: 'email',
              kind: 'email_otp',
              send_code_url: '/api/v1/auth/email/send-code',
              verify_code_url: '/api/v1/auth/email/verify',
            },
            { id: 'demo', kind: 'demo', login_url: '/api/v1/auth/demo/login' },
          ],
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: true,
            email: true,
            events: true,
          },
          auth: { demo: true, registration_mode: 'invite_only', allow_org_create: false },
        });
      }
      if (url === '/api/v1/auth/email/send-code' && init?.method === 'POST') {
        return jsonResponse({ expires_in: 300, cooldown_seconds: 60 }, 200);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter
          initialEntries={[
            `/login?auth_error=registration_closed&provider=github&return_to=${encodeURIComponent(`/invitations/accept?token=${token}`)}`,
          ]}
        >
          <Routes>
            <Route path="/login" element={<LoginPage />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );

    expect(await screen.findByText(/当前暂未开放公开注册/)).toBeInTheDocument();
    await user.type(await screen.findByLabelText('邮箱地址'), 'invitee@example.com');
    await user.click(screen.getByRole('button', { name: '获取验证码' }));

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/auth/email/send-code',
        expect.objectContaining({
          method: 'POST',
          body: JSON.stringify({ email: 'invitee@example.com', invite_token: token }),
        }),
      );
    });
  });
});
