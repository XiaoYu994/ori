import { afterEach, describe, expect, it, vi } from 'vitest';
import { jsonResponse } from '@/test/test-utils';
import {
  APIError,
  apiDownloadFile,
  apiRequest,
  createIdempotencyKey,
  getErrorField,
  getErrorMessage,
  getErrorRequestId,
  setUnauthorizedHandler,
} from './api-client';
import { ENDPOINTS } from './endpoints';
import { resetRateLimit } from './rate-limit';

describe('apiRequest', () => {
  afterEach(() => {
    setUnauthorizedHandler(null);
    resetRateLimit();
    vi.restoreAllMocks();
  });

  it('sends credentials, X-Org-ID, Idempotency-Key, and JSON body', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValue(jsonResponse({ ok: true }, 200));

    const idemKey = createIdempotencyKey();
    expect(idemKey.length).toBeGreaterThanOrEqual(8);

    const result = await apiRequest<{ ok: boolean }>(ENDPOINTS.links.listCreate, {
      method: 'POST',
      orgId: 42,
      idempotencyKey: idemKey,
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
          'Idempotency-Key': idemKey,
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

  it('triggers onUnauthorized on 401 by default and parses structured APIError with field details', async () => {
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401),
    );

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
    expect(apiErr.code).toBe('UNAUTHORIZED');
    expect(apiErr.rawMessage).toBe('unauthorized');
    expect(apiErr.message).toBe('登录状态已失效，请重新登录');
    expect(getErrorMessage(apiErr)).toBe('登录状态已失效，请重新登录');
  });

  it('extracts details.field into APIError.field and getErrorField', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse(
        {
          code: 'INVALID_URL',
          message: 'link: invalid url: scheme must be http or https',
          details: { field: 'url' },
        },
        400,
      ),
    );

    let caught: unknown;
    try {
      await apiRequest(ENDPOINTS.links.listCreate, {
        method: 'POST',
        orgId: 1,
        body: { url: 'ftp://bad' },
      });
    } catch (err) {
      caught = err;
    }

    expect(caught).toBeInstanceOf(APIError);
    const apiErr = caught as APIError;
    expect(apiErr.code).toBe('INVALID_URL');
    expect(apiErr.field).toBe('url');
    expect(getErrorField(apiErr)).toBe('url');
  });

  it('does not trigger onUnauthorized when skipAuthRedirect is true', async () => {
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({ code: 'UNAUTHORIZED', message: 'unauthorized' }, 401),
    );

    await expect(apiRequest(ENDPOINTS.auth.me, { skipAuthRedirect: true })).rejects.toMatchObject({
      status: 401,
      code: 'UNAUTHORIZED',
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
      new Response(
        JSON.stringify({ code: 'RATE_LIMIT_EXCEEDED', message: 'rate limit exceeded' }),
        {
          status: 429,
          headers: {
            'Content-Type': 'application/json',
            'X-Request-ID': 'req-429-xyz',
            'Retry-After': '12',
          },
        },
      ),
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
    expect(apiErr.code).toBe('RATE_LIMIT_EXCEEDED');
    expect(apiErr.requestId).toBe('req-429-xyz');
    expect(apiErr.retryAfter).toBe(12);
    expect(apiErr.retryAt).toBeGreaterThan(Date.now());
    expect(apiErr.message).toContain('约 12 秒后可重试');
    expect(getErrorRequestId(apiErr)).toBe('req-429-xyz');
  });

  it('falls back to details.retry_after when Retry-After header is absent on 429', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse(
        {
          code: 'OTP_RATE_LIMITED',
          message: 'otp rate limited',
          details: { retry_after: 45 },
        },
        429,
      ),
    );

    await expect(apiRequest(ENDPOINTS.links.listCreate, { orgId: 1 })).rejects.toMatchObject({
      status: 429,
      code: 'OTP_RATE_LIMITED',
      retryAfter: 45,
    });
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

  it('supports rawBody with custom contentType for CSV upload', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValue(jsonResponse({ id: 9, status: 'pending' }, 202));

    const res = await apiRequest<{ id: number }>(ENDPOINTS.linkImports.listCreate, {
      method: 'POST',
      orgId: 7,
      rawBody: 'url,title\nhttps://example.com,Ex\n',
      contentType: 'text/csv; charset=utf-8',
      idempotencyKey: 'csv-idem-1',
    });

    expect(res.id).toBe(9);
    expect(fetchSpy).toHaveBeenCalledWith(
      ENDPOINTS.linkImports.listCreate,
      expect.objectContaining({
        method: 'POST',
        headers: {
          'X-Org-ID': '7',
          'Idempotency-Key': 'csv-idem-1',
          'Content-Type': 'text/csv; charset=utf-8',
        },
        body: 'url,title\nhttps://example.com,Ex\n',
      }),
    );
  });

  it('downloads CSV via apiDownloadFile using Content-Disposition and parses JSON errors', async () => {
    const createUrlSpy = vi.fn(() => 'blob:mock-url');
    const revokeUrlSpy = vi.fn();
    Object.defineProperty(URL, 'createObjectURL', {
      value: createUrlSpy,
      writable: true,
      configurable: true,
    });
    Object.defineProperty(URL, 'revokeObjectURL', {
      value: revokeUrlSpy,
      writable: true,
      configurable: true,
    });
    const clickSpy = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(() => undefined);

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response('code,url\nabc,https://example.com\n', {
        status: 200,
        headers: {
          'Content-Type': 'text/csv; charset=utf-8',
          'Content-Disposition': 'attachment; filename="links-report.csv"',
        },
      }),
    );

    const filename = await apiDownloadFile(ENDPOINTS.links.export, 'links.csv', { orgId: 3 });
    expect(filename).toBe('links-report.csv');
    expect(createUrlSpy).toHaveBeenCalledTimes(1);
    expect(clickSpy).toHaveBeenCalledTimes(1);

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      jsonResponse({ code: 'IMPORT_JOB_NOT_FOUND', message: 'import job not found' }, 404),
    );
    await expect(
      apiDownloadFile(ENDPOINTS.linkImports.errorsCSV(99), 'errors.csv', { orgId: 3 }),
    ).rejects.toMatchObject({
      status: 404,
      code: 'IMPORT_JOB_NOT_FOUND',
    });

    vi.unstubAllGlobals();
  });
});
