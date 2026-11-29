import { useEffect, useState } from 'react';
import { AlertCircle, Clock } from 'lucide-react';
import { APIError } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { getRemainingSeconds, isRateLimitError } from '@/lib/rate-limit';
import { CopyButton } from './CopyButton';
import { Button } from './ui/button';

interface ErrorAlertProps {
  message: string;
  requestId?: string;
  error?: unknown;
  onRetry?: () => void;
  compact?: boolean;
  className?: string;
}

interface RateLimitCountdownAlertProps extends ErrorAlertProps {
  retryUntil?: number;
}

function RateLimitCountdownAlert({
  message,
  requestId,
  retryUntil,
  onRetry,
  compact = false,
  className,
}: RateLimitCountdownAlertProps) {
  const [remaining, setRemaining] = useState(() => getRemainingSeconds(retryUntil));

  const active = retryUntil !== undefined && remaining > 0;
  useEffect(() => {
    if (!active || retryUntil === undefined) return;
    const timer = globalThis.setInterval(() => {
      const next = getRemainingSeconds(retryUntil);
      setRemaining(next);
      if (next <= 0) {
        globalThis.clearInterval(timer);
      }
    }, 500);
    return () => globalThis.clearInterval(timer);
  }, [active, retryUntil]);

  const hasTimer = retryUntil !== undefined;
  const coolingDown = hasTimer && remaining > 0;
  const displayMessage = hasTimer ? message.replace(/（约\s*\d+\s*秒后可重试）$/, '') : message;

  return (
    <div
      role="alert"
      className={cn(
        'flex items-center justify-between gap-3 border-[1.25px] border-amber-700/80 bg-amber-50/90 text-sm text-amber-950',
        compact ? 'rounded-lg px-3 py-2' : 'rounded-xl px-4 py-3',
        className,
      )}
    >
      <div className="flex min-w-0 flex-1 items-start gap-2">
        <Clock className="mt-0.5 size-4 shrink-0 text-amber-800" />
        <div className="min-w-0 space-y-1">
          <div className="break-words font-medium">{displayMessage}</div>
          {hasTimer && (
            <div className="text-xs text-amber-900/90">
              {coolingDown
                ? `请等待 ${remaining} 秒后再重试，避免连续点击加重限流`
                : '限流等待已结束，现在可以重试'}
            </div>
          )}
          {requestId && (
            <div className="flex items-center gap-1 font-mono text-xs text-amber-900/80">
              <span className="truncate" title={requestId}>
                请求编号：{requestId}
              </span>
              <CopyButton
                value={requestId}
                label="复制请求编号"
                toastMessage="已复制请求编号"
                size="xs"
                className="size-6 text-amber-900 hover:bg-amber-100 hover:text-amber-950"
              />
            </div>
          )}
        </div>
      </div>
      {onRetry && (
        <Button
          variant="outline"
          size="sm"
          disabled={coolingDown}
          onClick={onRetry}
          className="shrink-0 bg-card text-ink"
        >
          {coolingDown ? `稍候重试 (${remaining}s)` : '重试'}
        </Button>
      )}
    </div>
  );
}

/*
  统一错误提示组件：
  - 普通错误采用手绘印章红描边 + 浅红纸底，并在 5xx 或显式传入时展示可复制的 X-Request-ID；
  - 429 限流错误自动切换温和琥珀提示色并随 Retry-After 实时倒计时，冷却期禁用重试按钮防雪崩。
*/
export function ErrorAlert({
  message,
  requestId,
  error,
  onRetry,
  compact = false,
  className,
}: ErrorAlertProps) {
  const resolvedRequestId =
    requestId ?? (error instanceof APIError && error.status >= 500 ? error.requestId : undefined);

  if (isRateLimitError(error)) {
    const retryUntil = error.retryAt;
    return (
      <RateLimitCountdownAlert
        key={retryUntil ?? 'no-timer'}
        message={message}
        requestId={resolvedRequestId}
        retryUntil={retryUntil}
        onRetry={onRetry}
        compact={compact}
        className={className}
      />
    );
  }

  return (
    <div
      role="alert"
      className={cn(
        'flex items-center justify-between gap-3 border-[1.25px] border-stamp-red bg-red-50/90 text-sm text-[#991b1b]',
        compact ? 'rounded-lg px-3 py-2' : 'rounded-xl px-4 py-3',
        className,
      )}
    >
      <div className="flex min-w-0 flex-1 items-start gap-2">
        <AlertCircle className="mt-0.5 size-4 shrink-0 text-stamp-red" />
        <div className="min-w-0 space-y-1">
          <div className="break-words">{message}</div>
          {resolvedRequestId && (
            <div className="flex items-center gap-1 font-mono text-xs text-[#7f1d1d]">
              <span className="truncate" title={resolvedRequestId}>
                请求编号：{resolvedRequestId}
              </span>
              <CopyButton
                value={resolvedRequestId}
                label="复制请求编号"
                toastMessage="已复制请求编号"
                size="xs"
                className="size-6 text-[#7f1d1d] hover:bg-red-100 hover:text-[#7f1d1d]"
              />
            </div>
          )}
        </div>
      </div>
      {onRetry && (
        <Button variant="outline" size="sm" onClick={onRetry} className="shrink-0">
          重试
        </Button>
      )}
    </div>
  );
}
