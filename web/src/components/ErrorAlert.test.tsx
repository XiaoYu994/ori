import { act, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { TooltipProvider } from '@/components/ui/tooltip';
import { APIError } from '@/lib/api-client';
import { resetRateLimit } from '@/lib/rate-limit';
import { ErrorAlert } from './ErrorAlert';

describe('ErrorAlert', () => {
  afterEach(() => {
    resetRateLimit();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('renders 5xx error with copyable request ID and enabled retry button', () => {
    const onRetry = vi.fn();
    const err = new APIError(500, 'internal error', {
      code: 'INTERNAL_ERROR',
      requestId: 'req-500-abc',
    });

    render(
      <TooltipProvider>
        <ErrorAlert message="加载列表失败" error={err} onRetry={onRetry} />
      </TooltipProvider>,
    );

    expect(screen.getByRole('alert')).toHaveTextContent('加载列表失败');
    expect(screen.getByText('请求编号：req-500-abc')).toBeInTheDocument();

    const retryBtn = screen.getByRole('button', { name: '重试' });
    expect(retryBtn).toBeEnabled();
    fireEvent.click(retryBtn);
    expect(onRetry).toHaveBeenCalledTimes(1);
  });

  it('shows live countdown for 429 errors, disables retry until cooldown expires, and unlocks retry afterwards', () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-11-28T10:00:00Z'));

    const onRetry = vi.fn();
    const err = new APIError(429, 'rate limit exceeded', {
      code: 'RATE_LIMIT_EXCEEDED',
      retryAfter: 3,
    });

    render(
      <TooltipProvider>
        <ErrorAlert message={`加载短链失败：${err.message}`} error={err} onRetry={onRetry} />
      </TooltipProvider>,
    );

    const alert = screen.getByRole('alert');
    expect(alert).toHaveTextContent('加载短链失败：操作过于频繁，请稍候片刻再试');
    expect(alert).not.toHaveTextContent('约 3 秒后可重试');
    expect(alert).toHaveTextContent('请等待 3 秒后再重试');
    const disabledBtn = screen.getByRole('button', { name: '稍候重试 (3s)' });
    expect(disabledBtn).toBeDisabled();

    act(() => {
      vi.advanceTimersByTime(1000);
    });
    expect(alert).toHaveTextContent('请等待 2 秒后再重试');
    expect(screen.getByRole('button', { name: '稍候重试 (2s)' })).toBeDisabled();

    act(() => {
      vi.advanceTimersByTime(2000);
    });
    expect(alert).toHaveTextContent('限流等待已结束，现在可以重试');
    expect(alert).not.toHaveTextContent('约 3 秒后可重试');
    const unlockedBtn = screen.getByRole('button', { name: '重试' });
    expect(unlockedBtn).toBeEnabled();

    fireEvent.click(unlockedBtn);
    expect(onRetry).toHaveBeenCalledTimes(1);
  });
});
