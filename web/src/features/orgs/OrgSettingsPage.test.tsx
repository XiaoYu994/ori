import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Route, Routes } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ROUTE_PATTERNS } from '@/app/routes';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import { OrgSettingsPage } from './OrgSettingsPage';

function renderSettingsPage({
  role = 'owner',
  orgId = 1,
  orgName = 'Acme',
}: {
  role?: 'owner' | 'admin' | 'member' | 'viewer';
  orgId?: number;
  orgName?: string;
} = {}) {
  return renderWithOrg(
    <Routes>
      <Route path={ROUTE_PATTERNS.orgSettings} element={<OrgSettingsPage />} />
      <Route path={ROUTE_PATTERNS.onboarding} element={<div>onboarding page</div>} />
      <Route path={ROUTE_PATTERNS.orgLinks} element={<div>links page</div>} />
    </Routes>,
    { role, orgId, orgName, route: `/orgs/${orgId}/settings` },
  );
}

describe('OrgSettingsPage', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('allows owner to rename organization via PATCH /api/v1/org', async () => {
    const user = userEvent.setup();
    let patchBody: unknown = null;

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/members' && (!init?.method || init.method === 'GET')) {
        return jsonResponse({
          items: [
            {
              user_id: 7,
              email: 'alice@example.com',
              name: 'Alice',
              role: 'owner',
              joined_at: '2026-01-01T00:00:00Z',
            },
          ],
        });
      }
      if (url === '/api/v1/org' && init?.method === 'PATCH') {
        patchBody = JSON.parse(String(init.body));
        return jsonResponse({
          id: 1,
          name: 'Acme Renamed',
          role: 'owner',
          created_at: '2026-01-01T00:00:00Z',
        });
      }
      throw new Error(`unexpected fetch: ${init?.method ?? 'GET'} ${url}`);
    });

    renderSettingsPage({ role: 'owner', orgId: 1, orgName: 'Acme' });

    const input = screen.getByLabelText('组织名称');
    await user.clear(input);
    await user.type(input, '  Acme Renamed  ');
    await user.click(screen.getByRole('button', { name: '保存名称' }));

    await waitFor(() => {
      expect(patchBody).toEqual({ name: 'Acme Renamed' });
    });
  });

  it('shows read-only org name and hides danger zone for non-owner roles', async () => {
    const user = userEvent.setup();
    let leaveCalled = false;

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/org/leave' && init?.method === 'POST') {
        leaveCalled = true;
        return jsonResponse(null, 204);
      }
      throw new Error(`unexpected fetch: ${init?.method ?? 'GET'} ${url}`);
    });

    renderSettingsPage({ role: 'member', orgId: 2, orgName: 'Team Beta' });

    expect(screen.queryByLabelText('组织名称')).not.toBeInTheDocument();
    expect(screen.getByText('仅组织所有者可以修改组织名称。')).toBeInTheDocument();
    expect(screen.queryByText('危险操作')).not.toBeInTheDocument();

    const leaveBtn = screen.getByRole('button', { name: '退出组织' });
    expect(leaveBtn).toBeEnabled();
    await user.click(leaveBtn);

    const confirmBtn = await screen.findByRole('button', { name: '确认退出' });
    await user.click(confirmBtn);

    await waitFor(() => {
      expect(leaveCalled).toBe(true);
    });
    expect(await screen.findByText('onboarding page')).toBeInTheDocument();
  });

  it('disables leave button with hint when user is the sole owner', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (String(input) === '/api/v1/members') {
        return jsonResponse({
          items: [
            {
              user_id: 7,
              email: 'alice@example.com',
              name: 'Alice',
              role: 'owner',
              joined_at: '2026-01-01T00:00:00Z',
            },
            {
              user_id: 8,
              email: 'bob@example.com',
              name: 'Bob',
              role: 'member',
              joined_at: '2026-01-02T00:00:00Z',
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderSettingsPage({ role: 'owner', orgId: 1, orgName: 'Solo Org' });

    expect(
      await screen.findByText(/你是当前组织的唯一所有者，请先在成员管理中转让所有者角色后再退出/),
    ).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '退出组织' })).toBeDisabled();
  });

  it('allows owner to dissolve organization after typing exact org name', async () => {
    const user = userEvent.setup();
    let deleteBody: unknown = null;

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/members') {
        return jsonResponse({
          items: [
            {
              user_id: 7,
              email: 'alice@example.com',
              name: 'Alice',
              role: 'owner',
              joined_at: '2026-01-01T00:00:00Z',
            },
          ],
        });
      }
      if (url === '/api/v1/org' && init?.method === 'DELETE') {
        deleteBody = JSON.parse(String(init.body));
        return jsonResponse(null, 204);
      }
      throw new Error(`unexpected fetch: ${init?.method ?? 'GET'} ${url}`);
    });

    renderSettingsPage({ role: 'owner', orgId: 1, orgName: 'Acme Corp' });

    await user.click(screen.getByRole('button', { name: '解散组织' }));

    const confirmSubmit = await screen.findByRole('button', { name: '确认解散组织' });
    expect(confirmSubmit).toBeDisabled();

    const confirmInput = screen.getByLabelText(/请输入组织名称/);
    await user.type(confirmInput, 'Acme');
    expect(confirmSubmit).toBeDisabled();

    await user.type(confirmInput, ' Corp');
    expect(confirmSubmit).toBeEnabled();

    await user.click(confirmSubmit);

    await waitFor(() => {
      expect(deleteBody).toEqual({ confirm_name: 'Acme Corp' });
    });
    expect(await screen.findByText('onboarding page')).toBeInTheDocument();
  });
});
