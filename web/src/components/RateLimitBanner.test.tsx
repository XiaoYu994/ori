import { act, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { apiRequest } from '@/lib/api-client';
import { ENDPOINTS } from '@/lib/endpoints';
import { resetRateLimit } from '@/lib/rate-limit';
import { RateLimitBanner } from './RateLimitBanner';

describe('RateLimitBanner', () => {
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

  it('stays hidden initially, displays countdown on 429, ticks down, and auto-hides', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      new Response(
        JSON.stringify({ code: 'RATE_LIMIT_EXCEEDED', message: 'rate limit exceeded' }),
        {
          status: 429,
          headers: {
            'Content-Type': 'application/json',
            'Retry-After': '3',
          },
        },
      ),
    );

    render(<RateLimitBanner />);
    expect(screen.queryByRole('status')).not.toBeInTheDocument();

    await expect(apiRequest(ENDPOINTS.links.listCreate, { orgId: 1 })).rejects.toMatchObject({
      status: 429,
    });

    const banner = screen.getByRole('status');
    expect(banner).toHaveTextContent('操作过于频繁，请稍候片刻再试');
    expect(banner).toHaveTextContent('3s');

    act(() => {
      vi.advanceTimersByTime(1000);
    });
    expect(screen.getByRole('status')).toHaveTextContent('2s');

    act(() => {
      vi.advanceTimersByTime(2000);
    });
    expect(screen.queryByRole('status')).not.toBeInTheDocument();
  });

  it('allows manual dismissal and ignores OTP_COOLDOWN responses', async () => {
    vi.spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            code: 'OTP_COOLDOWN',
            message: 'cooldown',
            details: { retry_after: 60 },
          }),
          {
            status: 429,
            headers: { 'Content-Type': 'application/json' },
          },
        ),
      )
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({ code: 'RATE_LIMIT_EXCEEDED', message: 'rate limit exceeded' }),
          {
            status: 429,
            headers: { 'Content-Type': 'application/json', 'Retry-After': '8' },
          },
        ),
      );

    render(<RateLimitBanner />);

    await expect(
      apiRequest('/api/v1/auth/phone/send-code', { method: 'POST' }),
    ).rejects.toMatchObject({
      code: 'OTP_COOLDOWN',
    });
    expect(screen.queryByRole('status')).not.toBeInTheDocument();

    await expect(apiRequest(ENDPOINTS.links.listCreate, { orgId: 1 })).rejects.toMatchObject({
      code: 'RATE_LIMIT_EXCEEDED',
    });
    expect(screen.getByRole('status')).toHaveTextContent('8s');

    fireEvent.click(screen.getByRole('button', { name: '关闭限流提示' }));
    expect(screen.queryByRole('status')).not.toBeInTheDocument();
  });
});
