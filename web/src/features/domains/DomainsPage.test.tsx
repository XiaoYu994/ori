import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ENDPOINTS } from '@/lib/endpoints';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import { DomainsPage } from './DomainsPage';

function capabilitiesPayload(domainsEnabled = true) {
  return {
    auth_methods: [],
    features: {
      analytics: true,
      webhooks: true,
      risk_scan: true,
      email: false,
      events: true,
      domains: domainsEnabled,
    },
  };
}

describe('DomainsPage', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('renders custom domains with DNS TXT/CNAME setup, verify trigger, and force-delete confirmation', async () => {
    const user = userEvent.setup();
    const deleteUrls: string[] = [];

    const items = [
      {
        id: 11,
        host: 'go.acme.com',
        status: 'pending',
        txt_record_host: '_ori-verify.go.acme.com',
        verification_token: 'ori-verify-tok-11',
        cname_target: 's.example.com',
        active_link_count: 0,
        created_at: '2026-12-03T08:00:00Z',
        updated_at: '2026-12-03T08:00:00Z',
      },
      {
        id: 12,
        host: 'brand.acme.com',
        status: 'verified',
        txt_record_host: '_ori-verify.brand.acme.com',
        verification_token: 'ori-verify-tok-12',
        cname_target: 's.example.com',
        verified_at: '2026-12-03T09:00:00Z',
        active_link_count: 4,
        created_at: '2026-12-03T07:00:00Z',
        updated_at: '2026-12-03T09:00:00Z',
      },
    ];

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(capabilitiesPayload(true));
      }
      if (url === ENDPOINTS.domains.listCreate && (!init?.method || init.method === 'GET')) {
        return jsonResponse({ items });
      }
      if (url === ENDPOINTS.domains.verify(11) && init?.method === 'POST') {
        return jsonResponse(items[0], 202);
      }
      if (url.startsWith('/api/v1/domains/') && init?.method === 'DELETE') {
        deleteUrls.push(url);
        return new Response(null, { status: 204 });
      }
      throw new Error(`unexpected fetch: ${init?.method ?? 'GET'} ${url}`);
    });

    renderWithOrg(<DomainsPage />, { orgId: 3, role: 'owner' });

    expect(await screen.findByText('go.acme.com')).toBeInTheDocument();
    expect(screen.getByText('brand.acme.com')).toBeInTheDocument();
    expect(screen.getByText('记录类型：TXT')).toBeInTheDocument();
    expect(screen.getByText('_ori-verify.go')).toBeInTheDocument();
    expect(screen.getByText('_ori-verify.go.acme.com')).toBeInTheDocument();
    expect(screen.getByText('ori-verify-tok-11')).toBeInTheDocument();
    expect(screen.getByText('记录类型：CNAME')).toBeInTheDocument();
    expect(screen.getByText('已验证')).toBeInTheDocument();
    expect(screen.getByText('4 条活跃短链')).toBeInTheDocument();

    // Trigger DNS verification -> transitions button to awaiting state + provides full FQDN copy button
    expect(screen.getByRole('button', { name: '复制完整域名' })).toBeInTheDocument();
    const verifyButtons = screen.getAllByRole('button', { name: '验证 DNS' });
    await user.click(verifyButtons[0]!);
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        ENDPOINTS.domains.verify(11),
        expect.objectContaining({ method: 'POST' }),
      );
    });
    expect(await screen.findByRole('button', { name: '校验中…' })).toBeDisabled();

    // Delete verified domain with active links -> force=true
    const deleteButtons = screen.getAllByRole('button', { name: '删除' });
    await user.click(deleteButtons[1]!);
    expect(await screen.findByText(/强制删除自定义域名 brand\.acme\.com/)).toBeInTheDocument();
    expect(screen.getByText(/仍有 4 条活跃短链/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '强制删除域名' }));
    await waitFor(() => {
      expect(deleteUrls).toContain(ENDPOINTS.domains.detail(12, true));
    });
  });

  it('creates a new domain via dialog with local validation and idempotency key', async () => {
    const user = userEvent.setup();
    const list: Array<Record<string, unknown>> = [];

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(capabilitiesPayload(true));
      }
      if (url === ENDPOINTS.domains.listCreate && (!init?.method || init.method === 'GET')) {
        return jsonResponse({ items: list });
      }
      if (url === ENDPOINTS.domains.listCreate && init?.method === 'POST') {
        const body = JSON.parse(String(init.body)) as { host: string };
        const created = {
          id: 21,
          host: body.host,
          status: 'pending',
          txt_record_host: `_ori-verify.${body.host}`,
          verification_token: 'ori-verify-new-21',
          active_link_count: 0,
          created_at: '2026-12-03T10:00:00Z',
          updated_at: '2026-12-03T10:00:00Z',
        };
        list.push(created);
        return jsonResponse(created, 201);
      }
      throw new Error(`unexpected fetch: ${init?.method ?? 'GET'} ${url}`);
    });

    renderWithOrg(<DomainsPage />, { orgId: 5, role: 'admin' });

    const bindBtn = await screen.findByRole('button', { name: '绑定第一个域名' });
    await user.click(bindBtn);

    const hostInput = await screen.findByLabelText('品牌域名');
    await user.type(hostInput, 'https://bad');
    await user.click(screen.getByRole('button', { name: '添加域名' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('请输入合法域名');

    await user.clear(hostInput);
    await user.type(hostInput, 'GO.BRAND.IO.');
    await user.click(screen.getByRole('button', { name: '添加域名' }));

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        ENDPOINTS.domains.listCreate,
        expect.objectContaining({
          method: 'POST',
          body: JSON.stringify({ host: 'go.brand.io' }),
          headers: expect.objectContaining({
            'Idempotency-Key': expect.any(String),
          }),
        }),
      );
    });
    expect(await screen.findByText('go.brand.io')).toBeInTheDocument();
  });

  it('hides write controls for member role and renders empty state when feature disabled', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(capabilitiesPayload(true));
      }
      if (url === ENDPOINTS.domains.listCreate) {
        return jsonResponse({
          items: [
            {
              id: 31,
              host: 'go.member.io',
              status: 'verified',
              txt_record_host: '_ori-verify.go.member.io',
              verification_token: 'tok-31',
              active_link_count: 1,
              created_at: '2026-12-03T10:00:00Z',
              updated_at: '2026-12-03T10:00:00Z',
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const { unmount } = renderWithOrg(<DomainsPage />, { orgId: 7, role: 'member' });
    expect(await screen.findByText('go.member.io')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '添加域名' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '删除' })).not.toBeInTheDocument();
    unmount();

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(jsonResponse(capabilitiesPayload(false)));
    renderWithOrg(<DomainsPage />, { orgId: 7, role: 'owner' });
    expect(await screen.findByText('自定义域名功能暂未开启')).toBeInTheDocument();
  });

  it('shows relative _ori-verify host and apex A-record guidance for root domains', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(capabilitiesPayload(true));
      }
      if (url === ENDPOINTS.domains.listCreate) {
        return jsonResponse({
          items: [
            {
              id: 41,
              host: 'oril.ink',
              status: 'pending',
              txt_record_host: '_ori-verify.oril.ink',
              verification_token: 'ori-verify=deadbeef1234',
              cname_target: 's.example.com',
              active_link_count: 0,
              created_at: '2026-12-07T08:00:00Z',
              updated_at: '2026-12-07T08:00:00Z',
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<DomainsPage />, { orgId: 9, role: 'owner' });

    expect(await screen.findByText('oril.ink')).toBeInTheDocument();
    expect(screen.getByText('_ori-verify')).toBeInTheDocument();
    expect(screen.getByText('_ori-verify.oril.ink')).toBeInTheDocument();
    expect(screen.getByText('ori-verify=deadbeef1234')).toBeInTheDocument();
    expect(screen.getByText('记录类型：A 或 CNAME')).toBeInTheDocument();
    expect(screen.getByText(/请直接添加/)).toBeInTheDocument();
  });

  it('translates backend English DNS verification errors into clear Chinese', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(capabilitiesPayload(true));
      }
      if (url === ENDPOINTS.domains.listCreate) {
        return jsonResponse({
          items: [
            {
              id: 51,
              host: 'fail.acme.com',
              status: 'failed',
              txt_record_host: '_ori-verify.fail.acme.com',
              verification_token: 'ori-verify=tok51',
              last_error: 'DNS TXT record not found for _ori-verify.fail.acme.com',
              last_checked_at: '2026-12-08T08:00:00Z',
              active_link_count: 0,
              created_at: '2026-12-08T07:00:00Z',
              updated_at: '2026-12-08T08:00:00Z',
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<DomainsPage />, { orgId: 9, role: 'owner' });

    expect(
      await screen.findByText(
        '最近校验失败：未查到 _ori-verify.fail.acme.com 的 DNS TXT 记录，请确认解析已添加并等待生效',
      ),
    ).toBeInTheDocument();
    expect(screen.queryByText(/DNS TXT record not found/i)).not.toBeInTheDocument();
  });
});
