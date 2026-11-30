import { useEffect, useRef, useSyncExternalStore } from 'react';
import { notifyUnauthorized, parseRetryAfter } from './api-client';

/*
  基于 fetch + ReadableStream 的通用同源 SSE 客户端（零业务与 UI 耦合）：
  - 不用浏览器原生 window.EventSource，因为原生 API 无法携带自定义请求头 X-Org-ID；
  - 自动携带 credentials: 'same-origin' 与重连时的 Last-Event-ID；
  - 统一处理 401（触发全局未授权回跳并停止重连）、403/404（停止重连）、429（按 Retry-After 退避重连，不污染全局 API 限流条）、
    服务端下发 retry: 间隔、指数退避 + 随机抖动重连、65s 静默看门狗重连，以及 document visibilitychange 后台暂停与切回重连。
*/

const DEFAULT_INITIAL_RETRY_MS = 1_000;
const DEFAULT_MAX_RETRY_MS = 30_000;
const MIN_SERVER_RETRY_MS = 1_000;
const DEFAULT_IDLE_TIMEOUT_MS = 65_000;

interface StreamStatusEntry {
  token: symbol;
  status: EventStreamStatus;
}

const streamStatuses = new Map<number, StreamStatusEntry>();
const statusListeners = new Set<() => void>();

function emitStatusChange(): void {
  for (const listener of statusListeners) {
    listener();
  }
}

function setOrgStreamStatus(
  orgId: number | undefined,
  token: symbol,
  status: EventStreamStatus,
): void {
  if (!orgId || orgId <= 0) return;
  const current = streamStatuses.get(orgId);
  if (current && current.token !== token && status === 'closed') {
    return;
  }
  streamStatuses.set(orgId, { token, status });
  emitStatusChange();
}

function clearOrgStreamStatus(orgId: number | undefined, token: symbol): void {
  if (!orgId || orgId <= 0) return;
  const current = streamStatuses.get(orgId);
  if (current?.token === token) {
    streamStatuses.delete(orgId);
    emitStatusChange();
  }
}

function subscribeStreamStatus(listener: () => void): () => void {
  statusListeners.add(listener);
  return () => {
    statusListeners.delete(listener);
  };
}

export function getEventStreamStatus(orgId?: number): EventStreamStatus {
  if (!orgId || orgId <= 0) return 'idle';
  return streamStatuses.get(orgId)?.status ?? 'idle';
}

export function useEventStreamStatus(orgId?: number): EventStreamStatus {
  return useSyncExternalStore(
    subscribeStreamStatus,
    () => getEventStreamStatus(orgId),
    () => 'idle',
  );
}

export interface ServerSentEvent {
  id: string;
  event: string;
  data: string;
}

export type EventStreamStatus =
  'idle' | 'connecting' | 'open' | 'reconnecting' | 'paused' | 'closed';

export interface OpenEventStreamOptions {
  url: string;
  orgId?: number;
  initialRetryMs?: number;
  maxRetryMs?: number;
  idleTimeoutMs?: number;
  onEvent: (event: ServerSentEvent) => void;
  onResync?: () => void;
  onReconnect?: () => void;
  onStatusChange?: (status: EventStreamStatus) => void;
}

interface ParsedErrorMeta {
  code?: string;
  message: string;
  details?: Record<string, unknown>;
}

function parseErrorPayload(text: string, fallbackStatus: number): ParsedErrorMeta {
  if (text) {
    try {
      const parsed: unknown = JSON.parse(text);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        const obj = parsed as Record<string, unknown>;
        return {
          code: typeof obj.code === 'string' ? obj.code : undefined,
          message: typeof obj.message === 'string' ? obj.message : `HTTP ${fallbackStatus}`,
          details:
            obj.details && typeof obj.details === 'object' && !Array.isArray(obj.details)
              ? (obj.details as Record<string, unknown>)
              : undefined,
        };
      }
    } catch {
      // ignore invalid JSON error payload
    }
  }
  return { message: `HTTP ${fallbackStatus}` };
}

function computeJitteredDelay(baseMs: number): number {
  const factor = 0.8 + Math.random() * 0.4;
  return Math.max(200, Math.round(baseMs * factor));
}

interface SSELineParser {
  feed(chunk: string): void;
  finish(): void;
}

function createSSEParser(
  onFrame: (frame: ServerSentEvent) => void,
  onRetryMs: (ms: number) => void,
  initialLastEventId = '',
): SSELineParser {
  let buffer = '';
  let trailingCR = false;
  let lastEventId = initialLastEventId;
  let eventName = '';
  let dataLines: string[] = [];

  function dispatchIfReady(): void {
    if (dataLines.length === 0) {
      eventName = '';
      return;
    }
    onFrame({
      id: lastEventId,
      event: eventName || 'message',
      data: dataLines.join('\n'),
    });
    eventName = '';
    dataLines = [];
  }

  function processLine(line: string): void {
    if (line === '') {
      dispatchIfReady();
      return;
    }
    if (line.startsWith(':')) {
      return;
    }
    const colon = line.indexOf(':');
    let field: string;
    let value: string;
    if (colon === -1) {
      field = line;
      value = '';
    } else {
      field = line.slice(0, colon);
      value = line.slice(colon + 1);
      if (value.startsWith(' ')) {
        value = value.slice(1);
      }
    }

    switch (field) {
      case 'event':
        eventName = value;
        break;
      case 'data':
        dataLines.push(value);
        break;
      case 'id':
        if (!value.includes('\0')) {
          lastEventId = value;
        }
        break;
      case 'retry':
        if (/^\d+$/.test(value)) {
          onRetryMs(Number.parseInt(value, 10));
        }
        break;
    }
  }

  function consumeBuffer(flushAll: boolean): void {
    if (trailingCR) {
      trailingCR = false;
      if (buffer.startsWith('\n')) {
        buffer = buffer.slice(1);
      }
    }
    let start = 0;
    for (let i = 0; i < buffer.length; i++) {
      const ch = buffer[i];
      if (ch === '\n') {
        processLine(buffer.slice(start, i));
        start = i + 1;
      } else if (ch === '\r') {
        processLine(buffer.slice(start, i));
        if (i + 1 < buffer.length) {
          if (buffer[i + 1] === '\n') {
            i++;
          }
          start = i + 1;
        } else if (!flushAll) {
          trailingCR = true;
          start = i + 1;
        } else {
          start = i + 1;
        }
      }
    }
    buffer = buffer.slice(start);
    if (flushAll && buffer.length > 0) {
      processLine(buffer);
      buffer = '';
    }
  }

  return {
    feed(chunk: string): void {
      if (!chunk) return;
      buffer += chunk;
      consumeBuffer(false);
    },
    finish(): void {
      consumeBuffer(true);
    },
  };
}

export function openEventStream(opts: OpenEventStreamOptions): () => void {
  const initialRetryMs = Math.max(200, opts.initialRetryMs ?? DEFAULT_INITIAL_RETRY_MS);
  const maxRetryMs = Math.max(initialRetryMs, opts.maxRetryMs ?? DEFAULT_MAX_RETRY_MS);
  const idleTimeoutMs =
    opts.idleTimeoutMs === 0 ? 0 : Math.max(100, opts.idleTimeoutMs ?? DEFAULT_IDLE_TIMEOUT_MS);
  const streamToken = Symbol('event-stream');

  let disposed = false;
  let attempt = 0;
  let serverRetryMs = initialRetryMs;
  let lastEventId = '';
  let notifyReconnectOnOpen = false;
  let pausedByVisibility = false;
  let activeController: AbortController | null = null;
  let retryTimer: ReturnType<typeof setTimeout> | null = null;

  function clearRetryTimer(): void {
    if (retryTimer !== null) {
      globalThis.clearTimeout(retryTimer);
      retryTimer = null;
    }
  }

  function setStatus(status: EventStreamStatus): void {
    if (!disposed) {
      setOrgStreamStatus(opts.orgId, streamToken, status);
      opts.onStatusChange?.(status);
    }
  }

  function scheduleReconnect(minDelayMs = 0): void {
    if (disposed || pausedByVisibility) return;
    clearRetryTimer();
    const expDelay = Math.min(maxRetryMs, serverRetryMs * 2 ** Math.min(attempt, 6));
    attempt++;
    const delayMs = Math.max(minDelayMs, computeJitteredDelay(expDelay));
    setStatus('reconnecting');
    retryTimer = globalThis.setTimeout(() => {
      retryTimer = null;
      void connect();
    }, delayMs);
  }

  async function connect(): Promise<void> {
    if (disposed || pausedByVisibility) return;
    clearRetryTimer();
    activeController?.abort();

    const controller = new AbortController();
    activeController = controller;
    setStatus('connecting');

    const headers: Record<string, string> = {
      Accept: 'text/event-stream',
    };
    if (opts.orgId !== undefined && opts.orgId > 0) {
      headers['X-Org-ID'] = String(opts.orgId);
    }
    if (lastEventId !== '') {
      headers['Last-Event-ID'] = lastEventId;
    }

    let res: Response;
    try {
      res = await fetch(opts.url, {
        method: 'GET',
        credentials: 'same-origin',
        headers,
        signal: controller.signal,
      });
    } catch {
      if (disposed || controller.signal.aborted || pausedByVisibility) {
        return;
      }
      scheduleReconnect();
      return;
    }

    if (disposed || controller.signal.aborted || pausedByVisibility) {
      return;
    }

    if (!res.ok) {
      let text = '';
      try {
        text = await res.text();
      } catch {
        // ignore body read failures
      }
      if (res.status === 401) {
        notifyUnauthorized();
        setStatus('closed');
        disposed = true;
        return;
      }
      if (res.status === 403 || res.status === 404) {
        setStatus('closed');
        disposed = true;
        return;
      }
      if (res.status === 429) {
        const meta = parseErrorPayload(text, res.status);
        const headerRetryAfter = parseRetryAfter(res.headers.get('Retry-After'));
        const detailRetryAfter =
          typeof meta.details?.retry_after === 'number' &&
          Number.isInteger(meta.details.retry_after) &&
          meta.details.retry_after > 0
            ? meta.details.retry_after
            : undefined;
        const retryAfter = headerRetryAfter ?? detailRetryAfter;
        scheduleReconnect((retryAfter ?? 5) * 1000);
        return;
      }
      const headerRetryAfter = parseRetryAfter(res.headers.get('Retry-After'));
      scheduleReconnect(headerRetryAfter ? headerRetryAfter * 1000 : 0);
      return;
    }

    if (!res.body) {
      scheduleReconnect();
      return;
    }

    setStatus('open');
    attempt = 0;
    if (notifyReconnectOnOpen) {
      notifyReconnectOnOpen = false;
      opts.onReconnect?.();
    }

    const reader = res.body.getReader();
    const decoder = new TextDecoder('utf-8');
    const parser = createSSEParser(
      (frame) => {
        if (frame.id !== '') {
          lastEventId = frame.id;
        }
        if (frame.event === 'resync') {
          opts.onResync?.();
          return;
        }
        opts.onEvent(frame);
      },
      (retryMs) => {
        serverRetryMs = Math.min(maxRetryMs, Math.max(MIN_SERVER_RETRY_MS, retryMs));
      },
      lastEventId,
    );

    let timedOut = false;
    let idleTimer: ReturnType<typeof setTimeout> | null = null;
    const clearIdleTimer = () => {
      if (idleTimer !== null) {
        globalThis.clearTimeout(idleTimer);
        idleTimer = null;
      }
    };
    const resetIdleTimer = () => {
      clearIdleTimer();
      if (idleTimeoutMs <= 0 || disposed || pausedByVisibility) return;
      idleTimer = globalThis.setTimeout(() => {
        idleTimer = null;
        timedOut = true;
        controller.abort();
        void reader.cancel().catch(() => undefined);
      }, idleTimeoutMs);
    };

    resetIdleTimer();
    try {
      while (!disposed && !controller.signal.aborted && !pausedByVisibility) {
        const { done, value } = await reader.read();
        if (done) {
          parser.feed(decoder.decode());
          parser.finish();
          break;
        }
        if (value) {
          resetIdleTimer();
          parser.feed(decoder.decode(value, { stream: true }));
        }
      }
    } catch {
      if (disposed || pausedByVisibility || (controller.signal.aborted && !timedOut)) {
        return;
      }
    } finally {
      clearIdleTimer();
      if (activeController === controller) {
        activeController = null;
      }
      try {
        await reader.cancel();
      } catch {
        // ignore cancel error
      }
    }

    if (!disposed && !pausedByVisibility && (timedOut || !controller.signal.aborted)) {
      notifyReconnectOnOpen = true;
      scheduleReconnect();
    }
  }

  function handleVisibilityChange(): void {
    if (disposed || typeof document === 'undefined') return;
    if (document.visibilityState === 'hidden') {
      pausedByVisibility = true;
      clearRetryTimer();
      activeController?.abort();
      activeController = null;
      setStatus('paused');
      return;
    }
    if (pausedByVisibility) {
      pausedByVisibility = false;
      notifyReconnectOnOpen = true;
      attempt = 0;
      void connect();
    }
  }

  if (typeof document !== 'undefined') {
    document.addEventListener('visibilitychange', handleVisibilityChange);
    if (document.visibilityState === 'hidden') {
      pausedByVisibility = true;
      setStatus('paused');
    } else {
      void connect();
    }
  } else {
    void connect();
  }

  return () => {
    disposed = true;
    clearRetryTimer();
    activeController?.abort();
    activeController = null;
    if (typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', handleVisibilityChange);
    }
    setOrgStreamStatus(opts.orgId, streamToken, 'closed');
    clearOrgStreamStatus(opts.orgId, streamToken);
    opts.onStatusChange?.('closed');
  };
}

export interface UseEventSourceOptions extends Omit<OpenEventStreamOptions, 'url'> {
  url: string;
  enabled?: boolean;
}

export function useEventSource(opts: UseEventSourceOptions): void {
  const onEventRef = useRef(opts.onEvent);
  const onResyncRef = useRef(opts.onResync);
  const onReconnectRef = useRef(opts.onReconnect);
  const onStatusChangeRef = useRef(opts.onStatusChange);

  useEffect(() => {
    onEventRef.current = opts.onEvent;
    onResyncRef.current = opts.onResync;
    onReconnectRef.current = opts.onReconnect;
    onStatusChangeRef.current = opts.onStatusChange;
  });

  const enabled = opts.enabled ?? true;
  const { url, orgId, initialRetryMs, maxRetryMs, idleTimeoutMs } = opts;

  useEffect(() => {
    if (!enabled || !url) {
      return;
    }
    return openEventStream({
      url,
      orgId,
      initialRetryMs,
      maxRetryMs,
      idleTimeoutMs,
      onEvent: (ev) => onEventRef.current(ev),
      onResync: () => onResyncRef.current?.(),
      onReconnect: () => onReconnectRef.current?.(),
      onStatusChange: (status) => onStatusChangeRef.current?.(status),
    });
  }, [enabled, url, orgId, initialRetryMs, maxRetryMs, idleTimeoutMs]);
}
