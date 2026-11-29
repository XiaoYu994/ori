import { screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { toast } from 'sonner';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ENDPOINTS } from '@/lib/endpoints';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import { MembersPage } from './MembersPage';

describe('MembersPage', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('enforces admin boundary and requires confirmation before self-downgrade without leaking PATCH on cancel', async () => {
    const user = userEvent.setup();
    let bobRole: 'member' | 'viewer' = 'member';

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.members.detail(2) && init?.method === 'PATCH') {
        bobRole = 'viewer';
        return jsonResponse({
          user_id: 2,
          email: 'bob@example.com',
          name: 'Bob',
          role: 'viewer',
          joined_at: '2026-11-22T08:00:00Z',
        });
      }
      if (url === ENDPOINTS.members.detail(7) && init?.method === 'PATCH') {
        return jsonResponse({
          user_id: 7,
          email: 'alice@example.com',
          name: 'Alice',
          role: 'viewer',
          joined_at: '2026-11-21T08:00:00Z',
        });
      }
      if (url === ENDPOINTS.members.list) {
        return jsonResponse({
          items: [
            {
              user_id: 1,
              email: 'owner@example.com',
              name: 'Org Owner',
              role: 'owner',
              joined_at: '2026-11-20T08:00:00Z',
            },
            {
              user_id: 7,
              email: 'alice@example.com',
              name: 'Alice',
              role: 'admin',
              joined_at: '2026-11-21T08:00:00Z',
            },
            {
              user_id: 2,
              email: 'bob@example.com',
              name: 'Bob',
              role: bobRole,
              joined_at: '2026-11-22T08:00:00Z',
            },
          ],
        });
      }
      if (url === ENDPOINTS.invitations.listCreate) {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<MembersPage />, { orgId: 4, role: 'admin' });

    expect(await screen.findByText('Org Owner')).toBeInTheDocument();
    // Admin 不能修改 Owner 的角色，所以 Owner 这一行只渲染只读徽章而非下拉框。
    expect(screen.queryByLabelText('修改 owner@example.com 的角色')).not.toBeInTheDocument();

    const bobSelect = screen.getByRole('combobox', { name: '修改 bob@example.com 的角色' });
    await user.click(bobSelect);
    const listbox = await screen.findByRole('listbox');
    const optionLabels = within(listbox)
      .getAllByRole('option')
      .map((opt) => opt.textContent);
    expect(optionLabels).toEqual(['管理员', '成员', '只读成员']);

    await user.click(within(listbox).getByRole('option', { name: '只读成员' }));

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        ENDPOINTS.members.detail(2),
        expect.objectContaining({
          method: 'PATCH',
          headers: expect.objectContaining({ 'X-Org-ID': '4' }),
          body: JSON.stringify({ role: 'viewer' }),
        }),
      );
    });

    // 管理员调整自己角色时先弹出确认框，取消后不发 PATCH 请求。
    const aliceSelect = screen.getByRole('combobox', { name: '修改 alice@example.com 的角色' });
    await user.click(aliceSelect);
    await user.click(await screen.findByRole('option', { name: '只读成员' }));
    expect(await screen.findByText(/确认将自己的角色改为/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '取消' }));

    expect(
      fetchSpy.mock.calls.some(
        ([u, reqInit]) => u === ENDPOINTS.members.detail(7) && reqInit?.method === 'PATCH',
      ),
    ).toBe(false);
  });

  it('switches to invitations tab with pending badge count and exposes copy-login action', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.members.list) {
        return jsonResponse({ items: [] });
      }
      if (url === ENDPOINTS.invitations.listCreate) {
        return jsonResponse({
          items: [
            {
              id: 15,
              email: 'carol@example.com',
              role: 'member',
              status: 'pending',
              created_at: '2026-11-23T09:00:00Z',
            },
            {
              id: 16,
              email: 'done@example.com',
              role: 'viewer',
              status: 'accepted',
              created_at: '2026-11-22T09:00:00Z',
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<MembersPage />, { orgId: 4, role: 'owner' });

    expect(await screen.findByText('1 待加入')).toBeInTheDocument();
    await user.click(screen.getByRole('tab', { name: /邀请记录/ }));

    expect(await screen.findByText('carol@example.com')).toBeInTheDocument();
    expect(screen.getByText('待加入')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '复制登录入口' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '撤销邀请' })).toBeInTheDocument();
  });

  it('disables role selector for sole owner while allowing changes when multiple owners exist', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.members.list) {
        return jsonResponse({
          items: [
            {
              user_id: 7,
              email: 'alice@example.com',
              name: 'Alice',
              role: 'owner',
              joined_at: '2026-11-20T08:00:00Z',
            },
          ],
        });
      }
      if (url === ENDPOINTS.invitations.listCreate) {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<MembersPage />, { orgId: 4, role: 'owner' });

    const ownerSelect = await screen.findByLabelText('修改 alice@example.com 的角色');
    expect(ownerSelect).toBeDisabled();
    expect(fetchSpy.mock.calls.some(([, reqInit]) => reqInit?.method === 'PATCH')).toBe(false);
  });

  it.each([
    {
      label: 'automatic email notice when features.email is true',
      emailEnabled: true,
      invitee: 'dave@example.com',
      wantShown: /系统将自动向/,
      wantHidden: /当前未开启自动邀请邮件/,
    },
    {
      label: 'manual copy notice when features.email is false',
      emailEnabled: false,
      invitee: 'erin@example.com',
      wantShown: /当前未开启自动邀请邮件/,
      wantHidden: /系统将自动向/,
    },
  ])(
    'shows $label after creating invitation',
    async ({ emailEnabled, invitee, wantShown, wantHidden }) => {
      const user = userEvent.setup();
      vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
        const url = String(input);
        if (url === ENDPOINTS.capabilities) {
          return jsonResponse({
            auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
            features: { analytics: true, webhooks: true, risk_scan: true, email: emailEnabled },
          });
        }
        if (url === ENDPOINTS.members.list) {
          return jsonResponse({ items: [] });
        }
        if (url === ENDPOINTS.invitations.listCreate && init?.method === 'POST') {
          return jsonResponse(
            {
              id: 21,
              email: invitee,
              role: 'member',
              status: 'pending',
              created_at: '2026-11-26T09:00:00Z',
              invite_token: `orii_${'ab'.repeat(32)}`,
            },
            201,
          );
        }
        if (url === ENDPOINTS.invitations.listCreate) {
          return jsonResponse({ items: [] });
        }
        throw new Error(`unexpected fetch: ${url}`);
      });

      renderWithOrg(<MembersPage />, { orgId: 4, role: 'owner' });

      await user.click(await screen.findByRole('button', { name: '邀请成员' }));
      await user.type(await screen.findByLabelText('受邀人邮箱'), invitee);
      await user.click(screen.getByRole('button', { name: '发起邀请' }));

      expect(await screen.findByText('邀请已登记')).toBeInTheDocument();
      expect(screen.getByText(wantShown)).toBeInTheDocument();
      expect(screen.queryByText(wantHidden)).not.toBeInTheDocument();
      expect(screen.getByRole('button', { name: '复制邀请链接' })).toBeInTheDocument();
      expect(screen.getByText(/\/invitations\/accept\?token=orii_/)).toBeInTheDocument();
    },
  );

  it('creates an email-less direct invite link and renders email-less rows cleanly', async () => {
    const user = userEvent.setup();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse({
          auth_methods: [{ id: 'phone', kind: 'phone_otp' }],
          features: { analytics: true, webhooks: false, risk_scan: true, email: false },
        });
      }
      if (url === ENDPOINTS.members.list) {
        return jsonResponse({ items: [] });
      }
      if (url === ENDPOINTS.invitations.listCreate && init?.method === 'POST') {
        return jsonResponse(
          {
            id: 30,
            email: '',
            role: 'member',
            status: 'pending',
            created_at: '2026-11-27T09:00:00Z',
            invite_token: `orii_${'ef'.repeat(32)}`,
          },
          201,
        );
      }
      if (url === ENDPOINTS.invitations.listCreate) {
        return jsonResponse({
          items: [
            {
              id: 30,
              email: '',
              role: 'member',
              status: 'pending',
              created_at: '2026-11-27T09:00:00Z',
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<MembersPage />, { orgId: 4, role: 'owner' });

    await user.click(await screen.findByRole('tab', { name: /邀请记录/ }));
    expect(await screen.findByText('直兑链接邀请')).toBeInTheDocument();
    expect(screen.getByText('不限邮箱')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '复制登录入口' })).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '邀请成员' }));
    await user.click(screen.getByRole('radio', { name: /直兑链接（不限邮箱）/ }));
    expect(screen.queryByLabelText('受邀人邮箱')).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '生成直兑链接' }));

    expect(await screen.findByText('邀请已登记')).toBeInTheDocument();
    expect(screen.getByText(/已生成不限邮箱的一次性邀请链接/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '复制邀请链接' })).toBeInTheDocument();
    expect(fetchSpy).toHaveBeenCalledWith(
      ENDPOINTS.invitations.listCreate,
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ role: 'member' }),
      }),
    );

    // 剪贴板失败时不得在 toast 明文中泄露一次性 invite_token。
    const inviteToken = `orii_${'ef'.repeat(32)}`;
    vi.spyOn(navigator.clipboard, 'writeText').mockRejectedValueOnce(new Error('denied'));
    const infoSpy = vi.spyOn(toast, 'info').mockImplementation(() => '');
    await user.click(screen.getByRole('button', { name: '复制邀请链接' }));
    await waitFor(() => {
      expect(infoSpy).toHaveBeenCalledWith('剪贴板不可用，请选中上方完整链接手动复制');
    });
    expect(infoSpy).not.toHaveBeenCalledWith(expect.stringContaining(inviteToken));

    // 未成功复制前点「完成」会先拦截确认，避免误触永久丢失直兑链接。
    await user.click(screen.getByRole('button', { name: '完成' }));
    expect(await screen.findByText('尚未复制一次性直兑链接，确认离开？')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '确认关闭' }));
    await waitFor(() => {
      expect(screen.queryByText('邀请已登记')).not.toBeInTheDocument();
    });
  });

  it('shows owner-specific self-downgrade warning and keeps ConfirmDialog open until PATCH settles', async () => {
    const user = userEvent.setup();
    let resolvePatch: ((res: Response) => void) | undefined;

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.members.detail(7) && init?.method === 'PATCH') {
        return await new Promise<Response>((resolve) => {
          resolvePatch = resolve;
        });
      }
      if (url === ENDPOINTS.members.list) {
        return jsonResponse({
          items: [
            {
              user_id: 7,
              email: 'alice@example.com',
              name: 'Alice',
              role: 'owner',
              joined_at: '2026-11-20T08:00:00Z',
            },
            {
              user_id: 8,
              email: 'coowner@example.com',
              name: 'CoOwner',
              role: 'owner',
              joined_at: '2026-11-20T09:00:00Z',
            },
          ],
        });
      }
      if (url === ENDPOINTS.invitations.listCreate) {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<MembersPage />, { orgId: 4, role: 'owner' });

    const aliceSelect = await screen.findByRole('combobox', {
      name: '修改 alice@example.com 的角色',
    });
    await user.click(aliceSelect);
    await user.click(await screen.findByRole('option', { name: '管理员' }));

    const confirmBox = await screen.findByRole('alertdialog');
    expect(confirmBox).toHaveTextContent('失去所有者专属权限');

    await user.click(within(confirmBox).getByRole('button', { name: '确认变更' }));
    expect(screen.getByRole('alertdialog')).toBeInTheDocument();

    expect(resolvePatch).toBeDefined();
    resolvePatch?.(
      jsonResponse({
        user_id: 7,
        email: 'alice@example.com',
        name: 'Alice',
        role: 'admin',
        joined_at: '2026-11-20T08:00:00Z',
      }),
    );
    await waitFor(() => {
      expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument();
    });
  });
});
