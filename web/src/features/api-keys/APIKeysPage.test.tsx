import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { toast } from 'sonner';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ENDPOINTS } from '@/lib/endpoints';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import { APIKeysPage } from './APIKeysPage';

function capabilitiesPayload(mcpEnabled = true) {
  return {
    auth_methods: [],
    features: {
      analytics: true,
      webhooks: true,
      risk_scan: true,
      email: false,
      events: true,
      domains: true,
      mcp: mcpEnabled,
    },
  };
}

describe('APIKeysPage', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('blocks member role without firing /api/v1/api-keys request', () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');

    renderWithOrg(<APIKeysPage />, { orgId: 2, role: 'member' });

    expect(screen.getByText('仅所有者与管理员可管理 API Key')).toBeInTheDocument();
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('issues read-only key by default with GET curl, masks secret until revealed, and guards dismiss', async () => {
    const user = userEvent.setup();
    const plaintext = 'orik_' + 'a'.repeat(64);
    let issued = false;

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(capabilitiesPayload(true));
      }
      if (url === '/api/v1/members') {
        return jsonResponse({
          items: [
            {
              user_id: 7,
              email: 'alice@example.com',
              name: 'Alice',
              role: 'owner',
              joined_at: '2026-11-23T07:00:00Z',
            },
          ],
        });
      }
      if (url === '/api/v1/api-keys' && init?.method === 'POST') {
        issued = true;
        return jsonResponse(
          {
            id: 11,
            name: 'ci-reader',
            scopes: ['links:read'],
            status: 'active',
            created_by: 7,
            created_at: '2026-11-23T08:00:00Z',
            api_key: plaintext,
          },
          201,
        );
      }
      if (url === '/api/v1/api-keys') {
        return jsonResponse({
          items: issued
            ? [
                {
                  id: 11,
                  name: 'ci-reader',
                  scopes: ['links:read'],
                  status: 'active',
                  created_by: 7,
                  created_at: '2026-11-23T08:00:00Z',
                  last_used_at: '2026-11-24T09:00:00Z',
                },
              ]
            : [],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<APIKeysPage />, { orgId: 5, role: 'owner' });

    await screen.findByText('还没有组织 API Key');
    await user.click(screen.getByRole('button', { name: /创建第一把 API Key/ }));
    expect(await screen.findByRole('button', { name: '只读（推荐）' })).toHaveAttribute(
      'aria-pressed',
      'true',
    );
    await user.type(screen.getByLabelText('名称 / 备注（可选）'), 'ci-reader');
    await user.click(screen.getByRole('button', { name: '确认创建' }));

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/api-keys',
        expect.objectContaining({
          method: 'POST',
          body: JSON.stringify({
            name: 'ci-reader',
            scopes: ['links:read'],
          }),
        }),
      );
    });

    // 默认掩码防泄露，在原弹窗内平滑切换为一次性密钥结果视图。
    const secretNode = await screen.findByTestId('issued-api-key-secret');
    expect(secretNode).not.toHaveTextContent(plaintext);
    await user.click(screen.getByRole('button', { name: '显示明文密钥' }));
    expect(secretNode).toHaveTextContent(plaintext);

    // 仅含 links:read 权限时动态生成 GET 示例，且默认使用环境变量占位符。
    const curlNode = screen.getByTestId('issued-api-key-curl');
    expect(curlNode).toHaveTextContent('/api/v1/links?limit=10');
    expect(curlNode).toHaveTextContent('Authorization: Bearer $ORI_API_KEY');
    await user.click(screen.getByLabelText('在示例命令中填入本次明文'));
    expect(curlNode).toHaveTextContent(`Authorization: Bearer ${plaintext}`);

    // 未复制前点击关闭会先弹出二次确认拦截，避免误关丢失一次性明文。
    await user.click(screen.getByRole('button', { name: '我已保存，关闭' }));
    expect(await screen.findByText('尚未复制明文密钥，确认离开？')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '返回复制' }));

    // 复制密钥后按钮变为「完成」，可直接无阻断关闭弹窗。
    vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValueOnce(undefined);
    await user.click(screen.getByRole('button', { name: '复制密钥' }));
    await user.click(await screen.findByRole('button', { name: '完成' }));

    expect(await screen.findByText('ci-reader')).toBeInTheDocument();
    expect(screen.queryByText('#11')).not.toBeInTheDocument();
    expect(screen.getByText(/最近使用/)).toBeInTheDocument();
    expect(await screen.findByText('由 Alice 创建')).toBeInTheDocument();
  });

  it('shows unused state when last_used_at is absent', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(capabilitiesPayload(true));
      }
      if (url === '/api/v1/members') {
        return jsonResponse({ items: [] });
      }
      if (url === '/api/v1/api-keys') {
        return jsonResponse({
          items: [
            {
              id: 21,
              scopes: ['links:read'],
              status: 'active',
              created_at: '2026-11-23T08:00:00Z',
            },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<APIKeysPage />, { orgId: 5, role: 'admin' });

    expect(await screen.findByText('#21')).toBeInTheDocument();
    expect(screen.getByText('尚未使用')).toBeInTheDocument();
  });

  it('resets OneTimeSecretView mask and copied state on second key and uses safe toast fallback', async () => {
    const user = userEvent.setup();
    const secret1 = 'orik_' + 'a'.repeat(64);
    const secret2 = 'orik_' + 'b'.repeat(64);
    let seq = 0;

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(capabilitiesPayload(true));
      }
      if (url === '/api/v1/members') {
        return jsonResponse({ items: [] });
      }
      if (url === '/api/v1/api-keys' && init?.method === 'POST') {
        seq += 1;
        return jsonResponse(
          {
            id: seq === 1 ? 101 : 102,
            scopes: ['links:read'],
            status: 'active',
            created_at: '2026-11-27T08:00:00Z',
            api_key: seq === 1 ? secret1 : secret2,
          },
          201,
        );
      }
      if (url === '/api/v1/api-keys') {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<APIKeysPage />, { orgId: 5, role: 'owner' });

    await screen.findByText('还没有组织 API Key');
    await user.click(screen.getByRole('button', { name: /创建第一把 API Key/ }));
    await user.click(await screen.findByRole('button', { name: '确认创建' }));

    const secretNode1 = await screen.findByTestId('issued-api-key-secret');
    await user.click(screen.getByRole('button', { name: '显示明文密钥' }));
    expect(secretNode1).toHaveTextContent(secret1);
    vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValueOnce(undefined);
    await user.click(screen.getByRole('button', { name: '复制密钥' }));
    expect(await screen.findByRole('button', { name: '完成' })).toBeInTheDocument();

    // 在弹窗内点击「继续创建下一把」签发第二把密钥，必须重置遮罩态与复制状态。
    await user.click(screen.getByRole('button', { name: '继续创建下一把' }));
    await user.click(await screen.findByRole('button', { name: '确认创建' }));

    const secretNode2 = await screen.findByTestId('issued-api-key-secret');
    expect(secretNode2).not.toHaveTextContent(secret2);
    expect(screen.getByRole('button', { name: '我已保存，关闭' })).toBeInTheDocument();

    vi.spyOn(navigator.clipboard, 'writeText').mockRejectedValueOnce(new Error('denied'));
    const infoSpy = vi.spyOn(toast, 'info').mockImplementation(() => '');
    await user.click(screen.getByRole('button', { name: '复制密钥' }));

    await waitFor(() => {
      expect(infoSpy).toHaveBeenCalledWith('剪贴板不可用，请点击「显示明文」后手动复制');
    });
    expect(infoSpy).not.toHaveBeenCalledWith(expect.stringContaining(secret2));

    // 在示例命令中填入明文后，即使剪贴板失败也绝不能把明文泄露到 toast 中。
    await user.click(screen.getByLabelText('在示例命令中填入本次明文'));
    vi.spyOn(navigator.clipboard, 'writeText').mockRejectedValueOnce(new Error('denied'));
    infoSpy.mockClear();
    await user.click(screen.getByRole('button', { name: '复制命令' }));
    await waitFor(() => {
      expect(infoSpy).toHaveBeenCalledWith('剪贴板不可用，请从下方命令框手动复制');
    });
    expect(infoSpy).not.toHaveBeenCalledWith(expect.stringContaining(secret2));
  });

  it('does not render empty state simultaneously when initial load fails', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(capabilitiesPayload(true));
      }
      if (url === '/api/v1/members') {
        return jsonResponse({ items: [] });
      }
      if (url === '/api/v1/api-keys') {
        return jsonResponse({ code: 'INTERNAL_ERROR', message: 'internal error' }, 500);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<APIKeysPage />, { orgId: 5, role: 'owner' });

    expect(await screen.findByText(/加载 API Key 失败/)).toBeInTheDocument();
    expect(screen.queryByText('当前状态筛选下没有密钥')).not.toBeInTheDocument();
    expect(screen.queryByText('还没有组织 API Key')).not.toBeInTheDocument();
  });

  it('renders remote MCP setup guide with HTTP/stdio tabs and issued-key MCP snippet when enabled', async () => {
    const user = userEvent.setup();
    const plaintext = 'orik_' + 'c'.repeat(64);

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(capabilitiesPayload(true));
      }
      if (url === '/api/v1/members') {
        return jsonResponse({ items: [] });
      }
      if (url === '/api/v1/api-keys' && init?.method === 'POST') {
        return jsonResponse(
          {
            id: 55,
            name: 'remote-mcp',
            scopes: ['links:read', 'links:write', 'stats:read'],
            status: 'active',
            created_at: '2026-12-07T08:00:00Z',
            api_key: plaintext,
          },
          201,
        );
      }
      if (url === '/api/v1/api-keys') {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const { unmount } = renderWithOrg(<APIKeysPage />, { orgId: 5, role: 'owner' });

    expect(await screen.findByText('AI Agent / MCP 接入')).toBeInTheDocument();
    expect(screen.getByTestId('remote-mcp-endpoint')).toHaveTextContent('/api/v1/mcp');
    expect(screen.getByTestId('mcp-setup-snippet')).toHaveTextContent('"type": "http"');
    expect(screen.getByTestId('mcp-setup-snippet')).toHaveTextContent(
      '"Authorization": "Bearer $ORI_API_KEY"',
    );

    await user.click(screen.getByRole('tab', { name: '本地 stdio' }));
    expect(screen.getByTestId('mcp-setup-snippet')).toHaveTextContent('/usr/local/bin/ori-mcp');

    // 签发新密钥后切换到「远程 MCP」Tab，默认占位符，勾选后才填入明文。
    await user.click(screen.getByRole('button', { name: /创建第一把 API Key/ }));
    await user.click(await screen.findByRole('button', { name: '确认创建' }));
    await screen.findByTestId('issued-api-key-curl');

    await user.click(screen.getByRole('tab', { name: '远程 MCP' }));
    const mcpNode = screen.getByTestId('issued-api-key-mcp');
    expect(mcpNode).toHaveTextContent('/api/v1/mcp');
    expect(mcpNode).toHaveTextContent('Bearer $ORI_API_KEY');
    expect(mcpNode).not.toHaveTextContent(plaintext);

    await user.click(screen.getByLabelText('在示例命令中填入本次明文'));
    expect(mcpNode).toHaveTextContent(`Bearer ${plaintext}`);
    unmount();

    // 当服务端未开启 features.mcp 时隐藏 MCP 接入引导。
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(capabilitiesPayload(false));
      }
      if (url === '/api/v1/members' || url === '/api/v1/api-keys') {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(<APIKeysPage />, { orgId: 5, role: 'owner' });
    await screen.findByText('还没有组织 API Key');
    expect(screen.queryByText('AI Agent / MCP 接入')).not.toBeInTheDocument();
  });

  it('hides empty states when cached empty list fails to refetch', async () => {
    let failKeys = false;
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === ENDPOINTS.capabilities) {
        return jsonResponse(capabilitiesPayload(false));
      }
      if (url === '/api/v1/members') {
        return jsonResponse({ items: [] });
      }
      if (url === '/api/v1/api-keys') {
        if (failKeys) {
          return jsonResponse({ code: 'INTERNAL_ERROR', message: 'db down' }, 500);
        }
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const { queryClient } = renderWithOrg(<APIKeysPage />, { orgId: 5, role: 'owner' });
    expect(await screen.findByText('还没有组织 API Key')).toBeInTheDocument();

    failKeys = true;
    await queryClient.refetchQueries({ queryKey: ['orgs', 5, 'api-keys'] });

    expect(await screen.findByText(/加载 API Key 失败/)).toBeInTheDocument();
    expect(screen.queryByText('还没有组织 API Key')).not.toBeInTheDocument();
    expect(screen.queryByText('当前状态筛选下没有密钥')).not.toBeInTheDocument();
  });
});
