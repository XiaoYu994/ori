import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ENDPOINTS } from '@/lib/endpoints';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import { QuickShortenBar } from './QuickShortenBar';

describe('QuickShortenBar', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('reuses identical expires_at and Idempotency-Key on 24h retry, rotates after success/preset change, and displays X-Request-ID on 5xx', async () => {
    const user = userEvent.setup();
    let nowMs = Date.parse('2026-12-07T10:00:00.000Z');
    vi.spyOn(Date, 'now').mockImplementation(() => nowMs);

    const posts: Array<{ body: string; key: string }> = [];
    let attempt = 0;

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === ENDPOINTS.links.listCreate && init?.method === 'POST') {
        const headers = (init.headers ?? {}) as Record<string, string>;
        const body = String(init.body ?? '');
        posts.push({ body, key: headers['Idempotency-Key'] ?? '' });
        attempt += 1;
        if (attempt === 1) {
          return new Response(
            JSON.stringify({ code: 'INTERNAL_ERROR', message: 'upstream timeout' }),
            {
              status: 500,
              headers: {
                'Content-Type': 'application/json',
                'X-Request-ID': 'req-quick-500',
              },
            },
          );
        }
        const parsed = JSON.parse(body) as { url: string; expires_at?: string };
        return jsonResponse(
          {
            code: attempt === 2 ? 'Qck24h01' : 'Qck7d002',
            url: parsed.url,
            expires_at: parsed.expires_at,
            status: 'active',
            created_at: '2026-12-07T10:00:05Z',
          },
          201,
        );
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    renderWithOrg(
      <QuickShortenBar
        orgId={1}
        publicBaseUrl="https://s.example.com"
        quotaUnavailable={false}
        onShowQRCode={() => undefined}
      />,
      { orgId: 1, role: 'owner' },
    );

    await user.click(screen.getByRole('button', { name: '24h' }));
    await user.type(screen.getByLabelText('极速缩短长链接'), 'https://example.com/flash');
    await user.click(screen.getByRole('button', { name: /立即缩短/ }));

    // 5xx 错误横幅保留原始 APIError 以展示可复制的 X-Request-ID。
    expect(await screen.findByText('请求编号：req-quick-500')).toBeInTheDocument();

    // 模拟 5 秒后用户重试：必须发送完全一致的 expires_at 字节与相同的 Idempotency-Key，避免 422。
    nowMs += 5_000;
    await user.click(screen.getByRole('button', { name: /立即缩短/ }));

    expect(await screen.findByText('已生成：')).toBeInTheDocument();
    expect(posts).toHaveLength(2);
    expect(posts[0]?.key).toBeTruthy();
    expect(posts[1]?.key).toBe(posts[0]?.key);
    expect(posts[1]?.body).toBe(posts[0]?.body);
    expect(JSON.parse(posts[0]!.body)).toEqual({
      url: 'https://example.com/flash',
      expires_at: '2026-12-08T10:00:00.000Z',
    });

    // 成功后切换 7天并提交新链接：轮换新的 expires_at 与新的 Idempotency-Key。
    nowMs += 10_000;
    await user.click(screen.getByRole('button', { name: '7天' }));
    await user.type(screen.getByLabelText('极速缩短长链接'), 'https://example.com/flash');
    await user.click(screen.getByRole('button', { name: /立即缩短/ }));

    await waitFor(() => {
      expect(posts).toHaveLength(3);
    });
    expect(posts[2]?.key).toBeTruthy();
    expect(posts[2]?.key).not.toBe(posts[0]?.key);
    expect(JSON.parse(posts[2]!.body)).toEqual({
      url: 'https://example.com/flash',
      expires_at: '2026-12-14T10:00:15.000Z',
    });
  });

  it('passes APIError to ErrorAlert so 429 rate-limit shows Retry-After countdown', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      if (String(input) === ENDPOINTS.links.listCreate && init?.method === 'POST') {
        return new Response(
          JSON.stringify({ code: 'RATE_LIMIT_EXCEEDED', message: 'rate limit exceeded' }),
          {
            status: 429,
            headers: {
              'Content-Type': 'application/json',
              'Retry-After': '20',
            },
          },
        );
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(
      <QuickShortenBar orgId={1} quotaUnavailable={false} onShowQRCode={() => undefined} />,
      { orgId: 1, role: 'owner' },
    );

    await user.type(screen.getByLabelText('极速缩短长链接'), 'https://example.com/rate');
    await user.click(screen.getByRole('button', { name: /立即缩短/ }));

    expect(await screen.findByText(/请等待 \d+ 秒后再重试/)).toBeInTheDocument();
  });
});
