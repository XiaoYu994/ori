import { translateAPIError } from './error-messages';

/*
  api-client 是零业务路径依赖的通用同源 HTTP 客户端（类比 Go 的 internal/httpx）。
  - 始终携带 credentials: 'same-origin'，自动附带 HttpOnly 会话 Cookie；
  - 支持 AbortSignal 与默认请求超时，切换组织、卸载或弱网挂起时及时收敛；
  - 提取 X-Request-ID 与 Retry-After，保障故障可观测性与限流反馈；
  - 是否跳过全局 401 回跳由调用方通过 skipAuthRedirect 显式声明，底层绝不写死业务路径字符串。
*/

const DEFAULT_REQUEST_TIMEOUT_MS = 15_000;

export interface APIErrorDetails {
  requestId?: string;
  retryAfter?: number;
}

export class APIError extends Error {
  readonly status: number;
  readonly rawMessage: string;
  readonly requestId?: string;
  readonly retryAfter?: number;

  constructor(status: number, rawMessage: string, details?: APIErrorDetails) {
    const baseMessage = translateAPIError(rawMessage, status);
    const fullMessage =
      status === 429 && details?.retryAfter && details.retryAfter > 0
        ? `${baseMessage}（约 ${details.retryAfter} 秒后可重试）`
        : baseMessage;
    super(fullMessage);
    this.name = 'APIError';
    this.status = status;
    this.rawMessage = rawMessage;
    this.requestId = details?.requestId;
    this.retryAfter = details?.retryAfter;
  }
}

type UnauthorizedHandler = () => void;
let onUnauthorized: UnauthorizedHandler | null = null;

export function setUnauthorizedHandler(handler: UnauthorizedHandler | null): void {
  onUnauthorized = handler;
}

export interface RequestOptions {
  method?: 'GET' | 'POST' | 'PATCH' | 'DELETE';
  orgId?: number;
  body?: unknown;
  signal?: AbortSignal;
  // 传 0 可禁用默认超时；缺省使用 DEFAULT_REQUEST_TIMEOUT_MS。
  timeoutMs?: number;
  // 为 true 时收到 401 不触发全局登出跳转（例如 /me 初始探测或登出端点自身）。
  skipAuthRedirect?: boolean;
}

function parseRetryAfter(raw: string | null): number | undefined {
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

  let body: string | undefined;
  if (opts.body !== undefined) {
    headers['Content-Type'] = 'application/json';
    body = JSON.stringify(opts.body);
  }

  const timeoutMs = opts.timeoutMs ?? DEFAULT_REQUEST_TIMEOUT_MS;
  let signal: AbortSignal | undefined = opts.signal;
  let timeoutId: ReturnType<typeof setTimeout> | undefined;
  let timedOut = false;
  let abortListener: (() => void) | undefined;
  let callerSignal: AbortSignal | undefined;

  if (!opts.signal?.aborted && timeoutMs > 0) {
    const controller = new AbortController();
    signal = controller.signal;
    if (opts.signal) {
      callerSignal = opts.signal;
      abortListener = () => controller.abort(callerSignal?.reason);
      callerSignal.addEventListener('abort', abortListener, { once: true });
    }
    timeoutId = globalThis.setTimeout(() => {
      timedOut = true;
      controller.abort(new DOMException('Request timed out', 'TimeoutError'));
    }, timeoutMs);
  }

  let res: Response;
  let text = '';
  try {
    res = await fetch(path, {
      method: opts.method ?? 'GET',
      credentials: 'same-origin',
      headers,
      body,
      signal,
    });

    if (res.status === 204) {
      return undefined as T;
    }

    text = await res.text();
  } catch (err) {
    if (timedOut) {
      throw new APIError(408, 'request timed out');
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

  const requestId = res.headers.get('X-Request-ID')?.trim() || undefined;
  const retryAfter = parseRetryAfter(res.headers.get('Retry-After'));

  let parsed: unknown = undefined;
  let parseFailed = false;
  if (text) {
    try {
      parsed = JSON.parse(text);
    } catch {
      parsed = undefined;
      parseFailed = true;
    }
  }

  if (!res.ok) {
    const rawMessage =
      parsed && typeof parsed === 'object' && 'error' in parsed && typeof parsed.error === 'string'
        ? parsed.error
        : `HTTP ${res.status}`;

    if (res.status === 401 && !opts.skipAuthRedirect && onUnauthorized) {
      onUnauthorized();
    }

    throw new APIError(res.status, rawMessage, { requestId, retryAfter });
  }

  if (parseFailed) {
    throw new APIError(res.status, 'invalid response format', { requestId });
  }

  return parsed as T;
}

export function getErrorMessage(err: unknown): string {
  if (err instanceof APIError) return err.message;
  if (err instanceof Error) return translateAPIError(err.message);
  return '请求失败，请稍后重试';
}

export function getErrorRequestId(err: unknown): string | undefined {
  return err instanceof APIError ? err.requestId : undefined;
}
