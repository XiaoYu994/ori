import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { APIError } from './api-client';
import {
  dismissRateLimit,
  getRateLimitSnapshot,
  getRemainingSeconds,
  reportRateLimit,
  resetRateLimit,
  subscribeRateLimit,
} from './rate-limit';

describe('rate-limit store', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-11-28T10:00:00Z'));
    resetRateLimit();
  });

  afterEach(() => {
    resetRateLimit();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('tracks countdown window, extends only for longer windows, and clears at zero', () => {
    const listener = vi.fn();
    const unsub = subscribeRateLimit(listener);

    reportRateLimit(
      new APIError(429, 'rate limit exceeded', { code: 'RATE_LIMIT_EXCEEDED', retryAfter: 3 }),
    );
    expect(getRateLimitSnapshot()).toMatchObject({
      retryAfter: 3,
      remaining: 3,
      code: 'RATE_LIMIT_EXCEEDED',
      baseMessage: '操作过于频繁，请稍候片刻再试',
    });

    // 更短的新限流窗口不会覆盖已有更长冷却。
    reportRateLimit(
      new APIError(429, 'rate limit exceeded', { code: 'RATE_LIMIT_EXCEEDED', retryAfter: 1 }),
    );
    expect(getRateLimitSnapshot()?.remaining).toBe(3);

    // 更长的窗口会顺延冷却。
    reportRateLimit(
      new APIError(429, 'rate limit exceeded', { code: 'RATE_LIMIT_EXCEEDED', retryAfter: 5 }),
    );
    expect(getRateLimitSnapshot()?.remaining).toBe(5);

    vi.advanceTimersByTime(1000);
    expect(getRateLimitSnapshot()?.remaining).toBe(4);

    vi.advanceTimersByTime(4000);
    expect(getRateLimitSnapshot()).toBeNull();
    expect(listener).toHaveBeenCalled();
    unsub();
  });

  it('ignores non-429 errors and OTP_COOLDOWN', () => {
    reportRateLimit(
      new APIError(500, 'internal error', { code: 'INTERNAL_ERROR', retryAfter: 10 }),
    );
    expect(getRateLimitSnapshot()).toBeNull();

    reportRateLimit(new APIError(429, 'otp cooldown', { code: 'OTP_COOLDOWN', retryAfter: 60 }));
    expect(getRateLimitSnapshot()).toBeNull();
  });

  it('supports manual dismiss and safe remaining calculation', () => {
    expect(getRemainingSeconds(undefined)).toBe(0);
    expect(getRemainingSeconds(Date.now() - 100)).toBe(0);
    expect(getRemainingSeconds(Date.now() + 1200)).toBe(2);

    reportRateLimit(
      new APIError(429, 'rate limit exceeded', { code: 'RATE_LIMIT_EXCEEDED', retryAfter: 10 }),
    );
    expect(getRateLimitSnapshot()?.remaining).toBe(10);
    dismissRateLimit();
    expect(getRateLimitSnapshot()).toBeNull();
  });
});
