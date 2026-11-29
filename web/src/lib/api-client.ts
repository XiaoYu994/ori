import { type ErrorCode, translateAPIError } from './error-messages';
import { reportRateLimit } from './rate-limit';

/*
  api-client 是零业务路径依赖的通用同源 HTTP 客户端（类比 Go 的 internal/httpx）。
  - 始终携带 credentials: 'same-origin'，自动附带 HttpOnly 会话 Cookie；
  - 支持 AbortSignal 与默认请求超时，切换组织、卸载或弱网挂起时及时收敛；
  - 解析统一 {code, message, details} 错误模型、X-Request-ID 与 Retry-After，支持可选 Idempotency-Key；
  - 是否跳过全局 401 回跳由调用方通过 skipAuthRedirect 显式声明，底层绝不写死业务路径字符串。
*/

const DEFAULT_REQUEST_TIMEOUT_MS = 15_000;
const DEFAULT_DOWNLOAD_TIMEOUT_MS = 60_000;

export interface APIErrorDetails {
  code?: ErrorCode | string;
  details?: Record<string, unknown>;
  requestId?: string;
  retryAfter?: number;
}

export class APIError extends Error {
  readonly status: number;
  readonly code?: ErrorCode | string;
  readonly rawMessage: string;
  readonly details?: Record<string, unknown>;
  readonly field?: string;
  readonly requestId?: string;
  readonly retryAfter?: number;
  readonly retryAt?: number;

  constructor(status: number, rawMessage: string, opts?: APIErrorDetails) {
    const baseMessage = translateAPIError(rawMessage, status, opts?.code);
    const fullMessage =
      status === 429 && opts?.retryAfter && opts.retryAfter > 0
        ? `${baseMessage}（约 ${opts.retryAfter} 秒后可重试）`
        : baseMessage;
    super(fullMessage);
    this.name = 'APIError';
    this.status = status;
    this.code = opts?.code;
    this.rawMessage = rawMessage;
    this.details = opts?.details;
    this.field = typeof opts?.details?.field === 'string' ? opts.details.field : undefined;
    this.requestId = opts?.requestId;
    this.retryAfter = opts?.retryAfter;
    this.retryAt =
      status === 429 && opts?.retryAfter && opts.retryAfter > 0
        ? Date.now() + opts.retryAfter * 1000
        : undefined;
  }
}

type UnauthorizedHandler = () => void;
let onUnauthorized: UnauthorizedHandler | null = null;

export function setUnauthorizedHandler(handler: UnauthorizedHandler | null): void {
  onUnauthorized = handler;
}

export function notifyUnauthorized(): void {
  onUnauthorized?.();
}

export interface RequestOptions {
  method?: 'GET' | 'POST' | 'PATCH' | 'DELETE';
  orgId?: number;
  body?: unknown;
  rawBody?: BodyInit;
  contentType?: string;
  idempotencyKey?: string;
  signal?: AbortSignal;
  // 传 0 可禁用默认超时；缺省使用 DEFAULT_REQUEST_TIMEOUT_MS。
  timeoutMs?: number;
  // 为 true 时收到 401 不触发全局登出跳转（例如 /me 初始探测或登出端点自身）。
  skipAuthRedirect?: boolean;
}

export function createIdempotencyKey(): string {
  if (typeof globalThis.crypto?.randomUUID === 'function') {
    return globalThis.crypto.randomUUID();
  }
  return `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`;
}

export function parseRetryAfter(raw: string | null): number | undefined {
  const trimmed = raw?.trim();
  if (!trimmed || !/^\d+$/.test(trimmed)) return undefined;
  const seconds = Number.parseInt(trimmed, 10);
  return seconds > 0 ? seconds : undefined;
}

export async function apiRequest<T>(path: string, opts: RequestOptions = {}): Promise<T> {
  const headers: Record<string, string> = {};
  if (opts.orgId !== undefined) {
    headers['X-Org-ID'] = String(opts.orgId);
  }
  if (opts.idempotencyKey) {
    headers['Idempotency-Key'] = opts.idempotencyKey;
  }

  let body: BodyInit | undefined;
  if (opts.rawBody !== undefined) {
    body = opts.rawBody;
    if (opts.contentType) {
      headers['Content-Type'] = opts.contentType;
    }
  } else if (opts.body !== undefined) {
    headers['Content-Type'] = opts.contentType ?? 'application/json';
    body = JSON.stringify(opts.body);
  }

  return executeFetch<T>(
    path,
    {
      method: opts.method ?? 'GET',
      credentials: 'same-origin',
      headers,
      body,
    },
    opts.timeoutMs ?? DEFAULT_REQUEST_TIMEOUT_MS,
    opts.signal,
    opts.skipAuthRedirect,
    async (res) => {
      if (res.status === 204) {
        return undefined as T;
      }
      const text = await res.text();
      const requestId = res.headers.get('X-Request-ID')?.trim() || undefined;
      if (!text) {
        return undefined as T;
      }
      try {
        return JSON.parse(text) as T;
      } catch {
        throw new APIError(res.status, 'invalid response format', { requestId });
      }
    },
  );
}

export async function apiDownloadFile(
  path: string,
  fallbackFilename: string,
  opts: Omit<RequestOptions, 'body' | 'rawBody' | 'contentType'> = {},
): Promise<string> {
  const headers: Record<string, string> = {};
  if (opts.orgId !== undefined) {
    headers['X-Org-ID'] = String(opts.orgId);
  }
  return executeFetch<string>(
    path,
    {
      method: opts.method ?? 'GET',
      credentials: 'same-origin',
      headers,
    },
    opts.timeoutMs ?? DEFAULT_DOWNLOAD_TIMEOUT_MS,
    opts.signal,
    opts.skipAuthRedirect,
    async (res) => {
      const blob = await res.blob();
      const resolvedName =
        extractDownloadFilename(res.headers.get('Content-Disposition')) ?? fallbackFilename;
      triggerBlobDownload(blob, resolvedName);
      return resolvedName;
    },
  );
}

async function executeFetch<T>(
  path: string,
  init: Omit<RequestInit, 'signal'>,
  timeoutMs: number,
  callerSignalInput: AbortSignal | undefined,
  skipAuthRedirect: boolean | undefined,
  onSuccess: (res: Response) => Promise<T>,
): Promise<T> {
  let signal: AbortSignal | undefined = callerSignalInput;
  let timeoutId: ReturnType<typeof setTimeout> | undefined;
  let timedOut = false;
  let abortListener: (() => void) | undefined;
  let callerSignal: AbortSignal | undefined;

  if (!callerSignalInput?.aborted && timeoutMs > 0) {
    const controller = new AbortController();
    signal = controller.signal;
    if (callerSignalInput) {
      callerSignal = callerSignalInput;
      abortListener = () => controller.abort(callerSignal?.reason);
      callerSignal.addEventListener('abort', abortListener, { once: true });
    }
    timeoutId = globalThis.setTimeout(() => {
      timedOut = true;
      controller.abort(new DOMException('Request timed out', 'TimeoutError'));
    }, timeoutMs);
  }

  try {
    const res = await fetch(path, {
      ...init,
      signal,
    });
    if (!res.ok) {
      const text = await res.text();
      throwAPIErrorFromResponse(res, text, skipAuthRedirect);
    }
    return await onSuccess(res);
  } catch (err) {
    if (timedOut) {
      throw new APIError(408, 'request timed out', { code: 'REQUEST_TIMEOUT' });
    }
    throw err;
  } finally {
    if (timeoutId !== undefined) {
      globalThis.clearTimeout(timeoutId);
    }
    if (callerSignal && abortListener) {
      callerSignal.removeEventListener('abort', abortListener);
    }
  }
}

function throwAPIErrorFromResponse(
  res: Response,
  text: string,
  skipAuthRedirect: boolean | undefined,
): never {
  const requestId = res.headers.get('X-Request-ID')?.trim() || undefined;
  const headerRetryAfter = parseRetryAfter(res.headers.get('Retry-After'));

  let parsed: unknown = undefined;
  if (text) {
    try {
      parsed = JSON.parse(text);
    } catch {
      parsed = undefined;
    }
  }

  const obj =
    parsed && typeof parsed === 'object' && !Array.isArray(parsed)
      ? (parsed as Record<string, unknown>)
      : undefined;
  const code = typeof obj?.code === 'string' ? obj.code : undefined;
  const rawMessage = typeof obj?.message === 'string' ? obj.message : `HTTP ${res.status}`;
  const details =
    obj?.details && typeof obj.details === 'object' && !Array.isArray(obj.details)
      ? (obj.details as Record<string, unknown>)
      : undefined;
  const detailRetryAfter =
    typeof details?.retry_after === 'number' &&
    Number.isInteger(details.retry_after) &&
    details.retry_after > 0
      ? details.retry_after
      : undefined;
  const retryAfter = headerRetryAfter ?? detailRetryAfter;

  if (res.status === 401 && !skipAuthRedirect && onUnauthorized) {
    onUnauthorized();
  }

  const apiErr = new APIError(res.status, rawMessage, { code, details, requestId, retryAfter });
  if (apiErr.status === 429) {
    reportRateLimit(apiErr);
  }
  throw apiErr;
}

function extractDownloadFilename(disposition: string | null): string | null {
  if (!disposition) return null;
  const utfMatch = /filename\*=UTF-8''([^;]+)/i.exec(disposition);
  if (utfMatch?.[1]) {
    try {
      const decoded = decodeURIComponent(utfMatch[1].trim().replaceAll(/^"|"$/g, ''));
      if (decoded) return decoded;
    } catch {
      // Fall back to regular filename parameter.
    }
  }
  const plainMatch = /filename="?([^";]+)"?/i.exec(disposition);
  if (plainMatch?.[1]) {
    const cleaned = plainMatch[1].trim();
    if (cleaned) return cleaned;
  }
  return null;
}

function triggerBlobDownload(blob: Blob, filename: string): void {
  if (typeof URL.createObjectURL !== 'function') return;
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = filename;
  a.rel = 'noopener';
  document.body.append(a);
  a.click();
  a.remove();
  globalThis.setTimeout(() => {
    URL.revokeObjectURL(url);
  }, 1000);
}

export function getErrorMessage(err: unknown): string {
  if (err instanceof APIError) return err.message;
  if (err instanceof Error) return translateAPIError(err.message);
  return '请求失败，请稍后重试';
}

export function getErrorRequestId(err: unknown): string | undefined {
  return err instanceof APIError ? err.requestId : undefined;
}

export function getErrorField(err: unknown): string | undefined {
  return err instanceof APIError ? err.field : undefined;
}
