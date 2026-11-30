import { renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setUnauthorizedHandler } from './api-client';
import {
  type EventStreamStatus,
  getEventStreamStatus,
  openEventStream,
  useEventSource,
  useEventStreamStatus,
} from './event-source';
import { getRateLimitSnapshot, resetRateLimit } from './rate-limit';

function sseStreamResponse(
  chunks: string[],
  options?: { keepOpen?: boolean; headers?: Record<string, string> },
): Response {
  const encoder = new TextEncoder();
  let controllerRef: ReadableStreamDefaultController<Uint8Array> | null = null;
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      controllerRef = controller;
      for (const chunk of chunks) {
        controller.enqueue(encoder.encode(chunk));
      }
      if (!options?.keepOpen) {
        controller.close();
      }
    },
    cancel() {
      controllerRef = null;
    },
  });
  void controllerRef;
  return new Response(stream, {
    status: 200,
    headers: {
      'Content-Type': 'text/event-stream',
      ...options?.headers,
    },
  });
}

describe('event-source', () => {
  beforeEach(() => {
    resetRateLimit();
    setUnauthorizedHandler(null);
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      value: 'visible',
    });
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    resetRateLimit();
    setUnauthorizedHandler(null);
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      value: 'visible',
    });
  });

  it('parses chunked SSE frames, multiline data, comments, resync and forwards X-Org-ID & Last-Event-ID', async () => {
    vi.useFakeTimers();
    const events: Array<{ id: string; event: string; data: string }> = [];
    const onResync = vi.fn();
    let callCount = 0;
    const seenHeaders: Array<Headers> = [];

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (_url, init) => {
      seenHeaders.push(new Headers(init?.headers));
      callCount++;
      if (callCount === 1) {
        return sseStreamResponse([
          'retry: 2000\r\n: connected\r\n\r\n',
          'id: evt-1\nevent: link.risk_scan.ban',
          'ned\ndata: {"code":\ndata: "abc123"}\n\n: ping\n\n',
        ]);
      }
      return sseStreamResponse(['event: resync\ndata: {"reason":"reconnect"}\n\n'], {
        keepOpen: true,
      });
    });

    const stop = openEventStream({
      url: '/api/v1/events',
      orgId: 42,
      onEvent: (ev) => events.push(ev),
      onResync,
    });

    await vi.advanceTimersByTimeAsync(10);
    expect(events).toEqual([
      {
        id: 'evt-1',
        event: 'link.risk_scan.banned',
        data: '{"code":\n"abc123"}',
      },
    ]);
    expect(seenHeaders[0]?.get('X-Org-ID')).toBe('42');
    expect(seenHeaders[0]?.get('Accept')).toBe('text/event-stream');
    expect(seenHeaders[0]?.get('Last-Event-ID')).toBeNull();

    // 流结束按服务端 retry=2000 + 抖动重连，第二次连接应带上 Last-Event-ID 并触发 resync。
    await vi.advanceTimersByTimeAsync(3_000);
    expect(callCount).toBe(2);
    expect(seenHeaders[1]?.get('Last-Event-ID')).toBe('evt-1');
    expect(onResync).toHaveBeenCalledTimes(1);

    stop();
  });

  it('stops on 401/403/404 and notifies unauthorized only on 401', async () => {
    vi.useFakeTimers();
    const unauthorized = vi.fn();
    setUnauthorizedHandler(unauthorized);

    for (const status of [401, 403, 404]) {
      const fetchSpy = vi
        .spyOn(globalThis, 'fetch')
        .mockResolvedValue(new Response('{}', { status }));
      const statuses: EventStreamStatus[] = [];

      const stop = openEventStream({
        url: '/api/v1/events',
        onEvent: () => {},
        onStatusChange: (s) => statuses.push(s),
      });

      await vi.advanceTimersByTimeAsync(20_000);
      expect(fetchSpy).toHaveBeenCalledTimes(1);
      expect(statuses.at(-1)).toBe('closed');
      stop();
      fetchSpy.mockRestore();
    }

    expect(unauthorized).toHaveBeenCalledTimes(1);
  });

  it('does not trigger global rate limit banner and honors Retry-After delay on 429', async () => {
    vi.useFakeTimers();
    let calls = 0;
    vi.spyOn(globalThis, 'fetch').mockImplementation(async () => {
      calls++;
      if (calls === 1) {
        return new Response(
          JSON.stringify({
            code: 'RATE_LIMIT_EXCEEDED',
            message: 'too many streams',
          }),
          {
            status: 429,
            headers: { 'Retry-After': '4' },
          },
        );
      }
      return sseStreamResponse([': connected\n\n'], { keepOpen: true });
    });

    const stop = openEventStream({
      url: '/api/v1/events',
      orgId: 42,
      onEvent: () => {},
    });

    await vi.advanceTimersByTimeAsync(50);
    expect(calls).toBe(1);
    expect(getRateLimitSnapshot()).toBeNull();

    // 4 秒冷却结束前不应发起重试，超过后应重连。
    await vi.advanceTimersByTimeAsync(3_500);
    expect(calls).toBe(1);
    await vi.advanceTimersByTimeAsync(2_000);
    expect(calls).toBe(2);

    stop();
  });

  it('pauses when tab becomes hidden and immediately reconnects on visible', async () => {
    vi.useFakeTimers();
    const onReconnect = vi.fn();
    let abortedSignals: AbortSignal[] = [];

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (_url, init) => {
      if (init?.signal) {
        abortedSignals.push(init.signal);
      }
      return sseStreamResponse([': connected\n\n'], { keepOpen: true });
    });

    const stop = openEventStream({
      url: '/api/v1/events',
      orgId: 7,
      onEvent: () => {},
      onReconnect,
    });

    await vi.advanceTimersByTimeAsync(20);
    expect(fetchSpy).toHaveBeenCalledTimes(1);

    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      value: 'hidden',
    });
    document.dispatchEvent(new Event('visibilitychange'));
    expect(abortedSignals[0]?.aborted).toBe(true);

    // 后台期间不重连。
    await vi.advanceTimersByTimeAsync(10_000);
    expect(fetchSpy).toHaveBeenCalledTimes(1);

    // 切回前台立即重连并触发 onReconnect。
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      value: 'visible',
    });
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(20);
    expect(fetchSpy).toHaveBeenCalledTimes(2);
    expect(onReconnect).toHaveBeenCalledTimes(1);

    abortedSignals = [];
    stop();
  });

  it('useEventSource only connects when enabled and reconnects cleanly when orgId changes', async () => {
    vi.useFakeTimers();
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(async () => sseStreamResponse([': connected\n\n'], { keepOpen: true }));

    const { rerender, unmount } = renderHook(
      ({ enabled, orgId }: { enabled: boolean; orgId: number }) =>
        useEventSource({
          url: '/api/v1/events',
          orgId,
          enabled,
          onEvent: () => {},
        }),
      { initialProps: { enabled: false, orgId: 1 } },
    );

    await vi.advanceTimersByTimeAsync(20);
    expect(fetchSpy).not.toHaveBeenCalled();

    rerender({ enabled: true, orgId: 1 });
    await vi.advanceTimersByTimeAsync(20);
    expect(fetchSpy).toHaveBeenCalledTimes(1);

    rerender({ enabled: true, orgId: 2 });
    await vi.advanceTimersByTimeAsync(20);
    expect(fetchSpy).toHaveBeenCalledTimes(2);
    expect(new Headers(fetchSpy.mock.calls[1]?.[1]?.headers).get('X-Org-ID')).toBe('2');

    unmount();
  });

  it('reconnects after idle watchdog timeout and updates useEventStreamStatus', async () => {
    vi.useFakeTimers();
    const onReconnect = vi.fn();
    let calls = 0;
    vi.spyOn(globalThis, 'fetch').mockImplementation(async () => {
      calls++;
      return sseStreamResponse([': connected\n\n'], { keepOpen: true });
    });

    const { result, unmount } = renderHook(() => {
      useEventSource({
        url: '/api/v1/events',
        orgId: 88,
        initialRetryMs: 200,
        idleTimeoutMs: 150,
        onEvent: () => {},
        onReconnect,
      });
      return useEventStreamStatus(88);
    });

    await vi.advanceTimersByTimeAsync(20);
    expect(calls).toBe(1);
    expect(result.current).toBe('open');

    // Wait past idle timeout (150ms) + jittered reconnect (up to ~240ms).
    await vi.advanceTimersByTimeAsync(500);
    expect(calls).toBeGreaterThanOrEqual(2);
    expect(onReconnect).toHaveBeenCalled();

    unmount();
    expect(getEventStreamStatus(88)).toBe('idle');
  });
});
