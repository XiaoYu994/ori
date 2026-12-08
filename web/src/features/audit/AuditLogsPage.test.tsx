import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Route, Routes } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ROUTE_PATTERNS } from '@/app/routes';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import { resolveAuditTimeWindow } from './api';
import { AuditLogsPage } from './AuditLogsPage';

describe('AuditLogsPage', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('blocks member role without firing /api/v1/audit-logs request', () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');

    renderWithOrg(<AuditLogsPage />, { orgId: 2, role: 'member' });

    expect(screen.getByText('仅所有者与管理员可查看审计日志')).toBeInTheDocument();
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('loads audit logs, renders url diff badges, filters by action, and fetches composite cursor page', async () => {
    const user = userEvent.setup();
    const compositeCursor = '1763970900000000000:20';

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const parsed = new URL(String(input), 'http://localhost');
      if (parsed.pathname === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: false, risk_scan: true, email: false },
        });
      }
      if (parsed.pathname === '/api/v1/audit-logs') {
        const cursor = parsed.searchParams.get('cursor');
        const action = parsed.searchParams.get('action');
        if (action === 'link.ban') {
          return jsonResponse({
            items: [
              {
                id: 20,
                actor_kind: 'system',
                action: 'link.ban',
                target_type: 'link',
                target_id: 'AbC12345',
                request_id: 'job:9',
                metadata: { reason: 'phishing', source: 'risk' },
                created_at: '2026-11-24T07:55:00Z',
              },
            ],
          });
        }
        if (cursor === compositeCursor) {
          return jsonResponse({
            items: [
              {
                id: 19,
                actor_kind: 'operator',
                action: 'tenant.limits_update',
                target_type: 'org',
                target_id: '5',
                metadata: { link_quota: 2000 },
                created_at: '2026-11-24T07:00:00Z',
              },
            ],
          });
        }
        if (!cursor && !action) {
          return jsonResponse({
            items: [
              {
                id: 22,
                actor_kind: 'user',
                actor_id: 7,
                actor_email: 'alice@example.com',
                actor_name: 'Alice',
                action: 'link.update',
                target_type: 'link',
                target_id: 'AbC12345',
                request_id: 'req-upd-22',
                metadata: {
                  fields: ['url'],
                  previous_url: 'https://old.example.com/v1',
                  url: 'https://new.example.com/v2',
                },
                created_at: '2026-11-24T08:05:00Z',
              },
              {
                id: 21,
                actor_kind: 'user',
                actor_id: 7,
                actor_email: 'alice@example.com',
                actor_name: 'Alice',
                action: 'member.role_update',
                target_type: 'member',
                target_id: '11',
                request_id: 'req-role-21',
                metadata: { previous_role: 'member', new_role: 'admin' },
                created_at: '2026-11-24T08:00:00Z',
              },
              {
                id: 20,
                actor_kind: 'system',
                action: 'link.ban',
                target_type: 'link',
                target_id: 'AbC12345',
                request_id: 'job:9',
                metadata: { reason: 'phishing', source: 'risk' },
                created_at: '2026-11-24T07:55:00Z',
              },
              {
                id: 19,
                actor_kind: 'api_key',
                actor_id: 42,
                actor_name: 'CI Deploy',
                action: 'link.create',
                target_type: 'link',
                target_id: 'XyZ98765',
                request_id: 'req-api-19',
                metadata: { url: 'https://api.example.com' },
                created_at: '2026-11-24T07:50:00Z',
              },
              {
                id: 18,
                actor_kind: 'system',
                action: 'link.purge',
                target_type: 'link',
                target_id: 'Old99999',
                request_id: 'cleanup:trashed_links',
                metadata: { trigger: 'retention' },
                created_at: '2026-11-24T07:45:00Z',
              },
              {
                id: 17,
                actor_kind: 'system',
                action: 'link.bulk_import',
                target_type: 'import_job',
                target_id: '88',
                request_id: 'job:88',
                metadata: { status: 'failed', reason: 'stale_timeout' },
                created_at: '2026-11-24T07:40:00Z',
              },
            ],
            next_cursor: compositeCursor,
          });
        }
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(<AuditLogsPage />, { orgId: 5, role: 'owner' });

    expect(await screen.findByText(/目标地址变更/)).toBeInTheDocument();
    expect(
      screen.getByText('https://old.example.com/v1 → https://new.example.com/v2'),
    ).toBeInTheDocument();
    expect(screen.getByText('成员 → 管理员')).toBeInTheDocument();
    expect(screen.getByText('安全风控系统')).toBeInTheDocument();
    expect(screen.getByText('CI Deploy (#42)')).toBeInTheDocument();
    expect(screen.getAllByTitle('后台系统')).toHaveLength(2);
    expect(screen.getByText('回收站过期清理')).toBeInTheDocument();
    expect(screen.getByText('任务超时中止')).toBeInTheDocument();
    expect(screen.getByText('失败')).toBeInTheDocument();
    expect(screen.getByText('钓鱼风险')).toBeInTheDocument();
    expect(screen.getByText('自动风控')).toBeInTheDocument();

    const actionSelect = screen.getByRole('combobox', { name: '按操作筛选' });
    await user.click(actionSelect);
    await waitFor(() => {
      expect(screen.queryByText('Webhooks')).not.toBeInTheDocument();
      expect(screen.queryByText('自定义域名')).not.toBeInTheDocument();
    });
    await user.keyboard('{Escape}');

    const targetLinks = screen.getAllByRole('link', { name: 'AbC12345' });
    expect(targetLinks[0]).toHaveAttribute('href', '/orgs/5/links/AbC12345');

    await user.click(screen.getByRole('button', { name: '加载更多记录' }));
    expect(await screen.findByTitle('平台管理员')).toBeInTheDocument();
    expect(
      fetchSpy.mock.calls.some(
        ([input]) =>
          new URL(String(input), 'http://localhost').searchParams.get('cursor') === compositeCursor,
      ),
    ).toBe(true);

    await user.click(screen.getByRole('combobox', { name: '按操作筛选' }));
    await user.click(await screen.findByRole('option', { name: '封禁短链' }));
    await waitFor(() => {
      expect(
        fetchSpy.mock.calls.some(
          ([input]) =>
            new URL(String(input), 'http://localhost').searchParams.get('action') === 'link.ban',
        ),
      ).toBe(true);
    });
    expect(screen.queryByText('Alice')).not.toBeInTheDocument();
    expect(await screen.findByText('AbC12345')).toBeInTheDocument();
  });

  it('syncs range, target, request_id, and metadata filters from/to URL query and blocks invalid submissions locally', async () => {
    const user = userEvent.setup();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const parsed = new URL(String(input), 'http://localhost');
      if (parsed.pathname === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: false, risk_scan: true, email: false },
        });
      }
      if (parsed.pathname === '/api/v1/audit-logs') {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(
      <Routes>
        <Route path={ROUTE_PATTERNS.orgAuditLogs} element={<AuditLogsPage />} />
      </Routes>,
      {
        orgId: 5,
        role: 'owner',
        route:
          '/orgs/5/audit-logs?range=90d&target_type=link&target_id=AbC12345&meta_key=previous_url&meta_value=https%3A%2F%2Fold.example.com',
      },
    );

    await waitFor(() => {
      const initialCall = fetchSpy.mock.calls.find(([input]) =>
        String(input).startsWith('/api/v1/audit-logs'),
      );
      expect(initialCall).toBeDefined();
      const params = new URL(String(initialCall![0]), 'http://localhost').searchParams;
      expect(params.get('from')).toBeTruthy();
      expect(params.get('target_type')).toBe('link');
      expect(params.get('target_id')).toBe('AbC12345');
      expect(params.get('meta_key')).toBe('previous_url');
      expect(params.get('meta_value')).toBe('https://old.example.com');
    });

    expect(screen.getByRole('combobox', { name: '时间范围' })).toHaveTextContent('近 90 天');
    expect(screen.getByRole('combobox', { name: '目标类型' })).toHaveTextContent('短链');
    expect(screen.getByLabelText('目标 ID')).toHaveValue('AbC12345');
    expect(screen.getByRole('combobox', { name: '元数据键' })).toHaveTextContent(
      '变更前地址（previous_url）',
    );
    expect(screen.getByLabelText('元数据值')).toHaveValue('https://old.example.com');

    // 元数据键必须成对填写，未成对时本地阻断提交。
    await user.click(screen.getByRole('combobox', { name: '元数据键' }));
    await user.click(await screen.findByRole('option', { name: '元数据键（可选）' }));
    await user.click(screen.getByRole('button', { name: '应用筛选' }));
    expect(screen.getByRole('alert')).toHaveTextContent('元数据筛选必须同时填写元数据键和匹配值');

    // 清空元数据值后提交 request_id 与 180d 时间窗。
    await user.clear(screen.getByLabelText('元数据值'));
    await user.type(screen.getByLabelText('请求编号'), 'job:42');
    await user.click(screen.getByRole('combobox', { name: '时间范围' }));
    await user.click(await screen.findByRole('option', { name: '近 180 天' }));
    await user.click(screen.getByRole('button', { name: '应用筛选' }));

    await waitFor(() => {
      expect(
        fetchSpy.mock.calls.some(([input]) => {
          const params = new URL(String(input), 'http://localhost').searchParams;
          return params.get('request_id') === 'job:42' && Boolean(params.get('from'));
        }),
      ).toBe(true);
    });

    // 自定义时间段 from > to 本地拒绝，不触发无效 400 请求。
    await user.click(screen.getByRole('combobox', { name: '时间范围' }));
    await user.click(await screen.findByRole('option', { name: '自定义时间段' }));
    const auditCallCountBeforeBadRange = fetchSpy.mock.calls.filter(([input]) =>
      String(input).startsWith('/api/v1/audit-logs'),
    ).length;
    const fromInput = screen.getByLabelText('起始日期');
    const toInput = screen.getByLabelText('结束日期');
    await user.clear(fromInput);
    await user.type(fromInput, '2026-11-28');
    await user.clear(toInput);
    await user.type(toInput, '2026-11-01');
    await user.click(screen.getByRole('button', { name: '应用筛选' }));
    expect(screen.getByRole('alert')).toHaveTextContent('开始日期不能晚于结束日期');
    const auditCallCountAfterBadRange = fetchSpy.mock.calls.filter(([input]) =>
      String(input).startsWith('/api/v1/audit-logs'),
    ).length;
    expect(auditCallCountAfterBadRange).toBe(auditCallCountBeforeBadRange);
  });

  it('includes Webhooks action group when features.webhooks is true', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: true, risk_scan: true, email: false },
        });
      }
      if (url === '/api/v1/audit-logs?limit=20') {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<AuditLogsPage />, { orgId: 5, role: 'owner' });

    const actionSelect = await screen.findByRole('combobox', { name: '按操作筛选' });
    await user.click(actionSelect);
    expect(await screen.findByText('Webhooks')).toBeInTheDocument();
  });

  it('uses local day bounds for custom range and clears stale target_id when switching target_type after clearing input', async () => {
    const customBounds = resolveAuditTimeWindow({
      range: 'custom',
      from: '2026-11-28',
      to: '2026-11-28',
    });
    expect(customBounds.from).toBe(new Date(2026, 10, 28, 0, 0, 0, 0).toISOString());
    expect(customBounds.to).toBe(new Date(2026, 10, 28, 23, 59, 59, 999).toISOString());

    const invalidBounds = resolveAuditTimeWindow({
      range: 'custom',
      from: '2026-02-30',
      to: '2026-11-28',
    });
    expect(invalidBounds.from).toBeUndefined();

    const user = userEvent.setup();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const parsed = new URL(String(input), 'http://localhost');
      if (parsed.pathname === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: false, risk_scan: true, email: false },
        });
      }
      if (parsed.pathname === '/api/v1/audit-logs') {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(
      <Routes>
        <Route path={ROUTE_PATTERNS.orgAuditLogs} element={<AuditLogsPage />} />
      </Routes>,
      {
        orgId: 5,
        role: 'owner',
        route: '/orgs/5/audit-logs?target_type=link&target_id=AbC12345',
      },
    );

    const targetIdInput = await screen.findByLabelText('目标 ID');
    expect(targetIdInput).toHaveValue('AbC12345');

    await user.clear(targetIdInput);
    await user.click(screen.getByRole('combobox', { name: '目标类型' }));
    await user.click(await screen.findByRole('option', { name: '标签' }));

    await waitFor(() => {
      const tagCalls = fetchSpy.mock.calls.filter(([input]) => {
        const parsed = new URL(String(input), 'http://localhost');
        return (
          parsed.pathname === '/api/v1/audit-logs' &&
          parsed.searchParams.get('target_type') === 'tag'
        );
      });
      expect(tagCalls.length).toBeGreaterThan(0);
      const latestCall = tagCalls[tagCalls.length - 1];
      const params = new URL(String(latestCall?.[0]), 'http://localhost').searchParams;
      expect(params.get('target_id')).toBeNull();
    });
  });

  it('exports audit logs CSV carrying active filter parameters', async () => {
    const user = userEvent.setup();
    Object.defineProperty(URL, 'createObjectURL', {
      value: vi.fn(() => 'blob:audit-csv'),
      writable: true,
      configurable: true,
    });
    Object.defineProperty(URL, 'revokeObjectURL', {
      value: vi.fn(),
      writable: true,
      configurable: true,
    });
    const clickSpy = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(() => undefined);

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const parsed = new URL(String(input), 'http://localhost');
      if (parsed.pathname === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: { analytics: true, webhooks: false, risk_scan: true, email: false },
        });
      }
      if (parsed.pathname === '/api/v1/audit-logs') {
        return jsonResponse({ items: [] });
      }
      if (parsed.pathname === '/api/v1/audit-logs/export') {
        return new Response('id,created_at,action\n1,2026-11-29T10:00:00Z,link.ban\n', {
          status: 200,
          headers: {
            'Content-Type': 'text/csv; charset=utf-8',
            'Content-Disposition': 'attachment; filename="audit-logs.csv"',
          },
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(
      <Routes>
        <Route path={ROUTE_PATTERNS.orgAuditLogs} element={<AuditLogsPage />} />
      </Routes>,
      {
        orgId: 5,
        role: 'owner',
        route: '/orgs/5/audit-logs?action=link.ban&actor_kind=system&range=7d',
      },
    );

    await user.click(screen.getByRole('combobox', { name: '执行者类型' }));
    await user.click(await screen.findByRole('option', { name: 'API Key' }));
    await waitFor(() => {
      expect(
        fetchSpy.mock.calls.some(([input]) => {
          const params = new URL(String(input), 'http://localhost').searchParams;
          return params.get('actor_kind') === 'api_key';
        }),
      ).toBe(true);
    });

    const exportBtn = await screen.findByRole('button', { name: '导出 CSV' });
    await user.click(exportBtn);

    await waitFor(() => {
      const exportCall = fetchSpy.mock.calls.find(([input]) =>
        String(input).startsWith('/api/v1/audit-logs/export'),
      );
      expect(exportCall).toBeDefined();
      const params = new URL(String(exportCall?.[0]), 'http://localhost').searchParams;
      expect(params.get('action')).toBe('link.ban');
      expect(params.get('actor_kind')).toBe('api_key');
      expect(params.get('from')).toBeTruthy();
      expect(params.get('limit')).toBeNull();
      expect(params.get('cursor')).toBeNull();
      expect(clickSpy).toHaveBeenCalledTimes(1);
    });

    vi.unstubAllGlobals();
  });

  it('gates custom-domain action group by features.domains, localizes domain_id/host metadata, and preserves domain_id on link audit targets', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const parsed = new URL(String(input), 'http://localhost');
      if (parsed.pathname === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [{ id: 'oidc', kind: 'redirect', login_url: '/api/v1/auth/oidc/login' }],
          features: {
            analytics: true,
            webhooks: false,
            risk_scan: false,
            email: false,
            domains: true,
          },
        });
      }
      if (parsed.pathname === '/api/v1/audit-logs') {
        return jsonResponse({
          items: [
            {
              id: 51,
              actor_kind: 'user',
              actor_id: 7,
              actor_name: 'Alice',
              action: 'link.create',
              target_type: 'link',
              target_id: 'promo',
              request_id: 'req-dom-51',
              metadata: {
                url: 'https://acme.example/promo',
                domain_id: 5,
                host: 'go.acme.com',
              },
              created_at: '2026-12-07T08:00:00Z',
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(<AuditLogsPage />, { orgId: 5, role: 'owner' });

    const promoLink = await screen.findByRole('link', { name: 'promo' });
    expect(promoLink).toHaveAttribute('href', '/orgs/5/links/promo?domain_id=5');
    expect(screen.getByText('域名编号:')).toBeInTheDocument();
    expect(screen.getByText('域名:')).toBeInTheDocument();
    expect(screen.getByText('go.acme.com')).toBeInTheDocument();
    expect(screen.queryByText('domain_id:')).not.toBeInTheDocument();
    expect(screen.queryByText('host:')).not.toBeInTheDocument();

    await user.click(screen.getByRole('combobox', { name: '按操作筛选' }));
    expect(await screen.findByText('自定义域名')).toBeInTheDocument();
  });

  it('collapses advanced filters by default and shows unapplied hint when advanced draft is edited', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const parsed = new URL(String(input), 'http://localhost');
      if (parsed.pathname === '/api/v1/capabilities') {
        return jsonResponse({
          auth_methods: [],
          features: { analytics: true, webhooks: false, risk_scan: false, email: false },
        });
      }
      if (parsed.pathname === '/api/v1/audit-logs') {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(<AuditLogsPage />, { orgId: 5, role: 'owner' });

    expect(await screen.findByRole('button', { name: /高级筛选/ })).toHaveAttribute(
      'aria-expanded',
      'false',
    );
    expect(screen.queryByLabelText('请求编号')).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /高级筛选/ }));
    const reqInput = await screen.findByLabelText('请求编号');
    await user.type(reqInput, 'req-99');
    expect(
      screen.getByText('当前存在未应用的筛选修改，请点击「应用筛选」或按 Enter 生效。'),
    ).toBeInTheDocument();

    // 即使已输入高级草稿，再次点击「高级筛选」仍可正常收起面板。
    await user.click(screen.getByRole('button', { name: /高级筛选/ }));
    expect(screen.getByRole('button', { name: /高级筛选/ })).toHaveAttribute(
      'aria-expanded',
      'false',
    );
    expect(screen.queryByLabelText('请求编号')).not.toBeInTheDocument();
  });
});
