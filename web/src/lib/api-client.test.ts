import { afterEach, describe, expect, it, vi } from 'vitest';
import { jsonResponse } from '@/test/test-utils';
import {
  APIError,
  apiRequest,
  getErrorMessage,
  getErrorRequestId,
  setUnauthorizedHandler,
} from './api-client';
import { ENDPOINTS } from './endpoints';

describe('apiRequest', () => {
  afterEach(() => {
    setUnauthorizedHandler(null);
    vi.restoreAllMocks();
  });

  it('sends credentials, X-Org-ID header, and JSON body', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValue(jsonResponse({ ok: true }, 200));

    const result = await apiRequest<{ ok: boolean }>(ENDPOINTS.links.listCreate, {
      method: 'POST',
      orgId: 42,
      body: { url: 'https://example.com' },
    });

    expect(result).toEqual({ ok: true });
    expect(fetchSpy).toHaveBeenCalledWith(
      ENDPOINTS.links.listCreate,
      expect.objectContaining({
        method: 'POST',
        credentials: 'same-origin',
        headers: {
          'X-Org-ID': '42',
          'Content-Type': 'application/json',
        },
        body: JSON.stringify({ url: 'https://example.com' }),
      }),
    );
  });

  it('returns undefined on 204 No Content', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(jsonResponse(null, 204));

    const result = await apiRequest<void>(ENDPOINTS.links.detail('AbCd1234'), {
      method: 'DELETE',
      orgId: 1,
    });

    expect(result).toBeUndefined();
  });

  it('triggers onUnauthorized on 401 by default and translates APIError', async () => {
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(jsonResponse({ error: 'unauthorized' }, 401));

    let caught: unknown;
    try {
      await apiRequest(ENDPOINTS.links.listCreate, { orgId: 1 });
    } catch (err) {
      caught = err;
    }

    expect(onUnauthorized).toHaveBeenCalledTimes(1);
    expect(caught).toBeInstanceOf(APIError);
    const apiErr = caught as APIError;
    expect(apiErr.status).toBe(401);
    expect(apiErr.rawMessage).toBe('unauthorized');
    expect(apiErr.message).toBe('登录状态已失效，请重新登录');
    expect(getErrorMessage(apiErr)).toBe('登录状态已失效，请重新登录');
  });

  it('does not trigger onUnauthorized when skipAuthRedirect is true', async () => {
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(jsonResponse({ error: 'unauthorized' }, 401));

    await expect(apiRequest(ENDPOINTS.auth.me, { skipAuthRedirect: true })).rejects.toMatchObject({
      status: 401,
      rawMessage: 'unauthorized',
    });

    expect(onUnauthorized).not.toHaveBeenCalled();
  });

  it('falls back to HTTP status message when response body is non-JSON', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response('Bad Gateway', { status: 502 }));

    await expect(apiRequest(ENDPOINTS.orgs.listCreate)).rejects.toMatchObject({
      status: 502,
      rawMessage: 'HTTP 502',
    });
  });

  it('extracts X-Request-ID and Retry-After headers into APIError', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      new Response(JSON.stringify({ error: 'rate limit exceeded' }), {
        status: 429,
        headers: {
          'Content-Type': 'application/json',
          'X-Request-ID': 'req-429-xyz',
          'Retry-After': '12',
        },
      }),
    );

    let caught: unknown;
    try {
      await apiRequest(ENDPOINTS.links.listCreate, { orgId: 1 });
    } catch (err) {
      caught = err;
    }

    expect(caught).toBeInstanceOf(APIError);
    const apiErr = caught as APIError;
    expect(apiErr.status).toBe(429);
    expect(apiErr.requestId).toBe('req-429-xyz');
    expect(apiErr.retryAfter).toBe(12);
    expect(apiErr.message).toContain('约 12 秒后可重试');
    expect(getErrorRequestId(apiErr)).toBe('req-429-xyz');
  });

  it('throws invalid response format when 2xx body is non-JSON', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      new Response('<html>gateway error</html>', {
        status: 200,
        headers: { 'X-Request-ID': 'req-bad-200' },
      }),
    );

    await expect(apiRequest(ENDPOINTS.links.listCreate, { orgId: 1 })).rejects.toMatchObject({
      status: 200,
      rawMessage: 'invalid response format',
      requestId: 'req-bad-200',
    });
  });

  it('throws 408 request timed out when timeoutMs expires', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(
      (_input, init) =>
        new Promise((_resolve, reject) => {
          init?.signal?.addEventListener(
            'abort',
            () => reject(new DOMException('Aborted', 'AbortError')),
            { once: true },
          );
        }),
    );

    await expect(
      apiRequest(ENDPOINTS.auth.me, { timeoutMs: 20, skipAuthRedirect: true }),
    ).rejects.toMatchObject({
      status: 408,
      rawMessage: 'request timed out',
    });
  });

  it('preserves caller AbortError instead of converting to 408 timeout', async () => {
    const caller = new AbortController();
    vi.spyOn(globalThis, 'fetch').mockImplementation(
      (_input, init) =>
        new Promise((_resolve, reject) => {
          init?.signal?.addEventListener(
            'abort',
            () => reject(new DOMException('Aborted', 'AbortError')),
            { once: true },
          );
        }),
    );

    const req = apiRequest(ENDPOINTS.auth.me, {
      signal: caller.signal,
      timeoutMs: 5000,
      skipAuthRedirect: true,
    });
    caller.abort();

    let caught: unknown;
    try {
      await req;
    } catch (err) {
      caught = err;
    }
    expect(caught).not.toBeInstanceOf(APIError);
    expect(caught).toMatchObject({ name: 'AbortError' });
  });
});
