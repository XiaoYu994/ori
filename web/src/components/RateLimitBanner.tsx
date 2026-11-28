import { useSyncExternalStore } from 'react';
import { Clock, X } from 'lucide-react';
import { cn } from '@/lib/cn';
import { dismissRateLimit, getRateLimitSnapshot, subscribeRateLimit } from '@/lib/rate-limit';
import { Button } from './ui/button';

interface RateLimitBannerProps {
  className?: string;
}

/*
  全局限流倒计时横幅：
  当任意控制台请求触发 429 + Retry-After 时在工作台顶部给出温和提示与实时倒计时，
  引导用户稍候片刻再操作，冷却结束或手动关闭后自动收起。
*/
export function RateLimitBanner({ className }: RateLimitBannerProps) {
  const notice = useSyncExternalStore(
    subscribeRateLimit,
    getRateLimitSnapshot,
    getRateLimitSnapshot,
  );

  if (!notice || notice.remaining <= 0) {
    return null;
  }

  return (
    <div
      role="status"
      aria-live="polite"
      className={cn(
        'flex items-center justify-between gap-3 rounded-xl border-[1.25px] border-amber-700/85 bg-amber-50/95 px-4 py-2.5 text-sm text-amber-950 ink-shadow-sm',
        className,
      )}
    >
      <div className="flex min-w-0 flex-1 items-center gap-2.5">
        <Clock className="size-4 shrink-0 text-amber-800" />
        <p className="min-w-0 text-xs font-medium leading-relaxed sm:text-sm">
          {notice.baseMessage}，请等待{' '}
          <span className="inline-flex items-center rounded-md border border-amber-800/35 bg-card px-1.5 py-0.5 font-mono text-xs font-bold tabular-nums text-amber-950">
            {notice.remaining}s
          </span>{' '}
          后再继续操作，避免连续点击加重限流。
        </p>
      </div>
      <Button
        type="button"
        variant="ghost"
        size="sm"
        aria-label="关闭限流提示"
        onClick={dismissRateLimit}
        className="h-7 shrink-0 px-2 text-xs text-amber-900 hover:bg-amber-100 hover:text-amber-950"
      >
        <X className="size-3.5" />
        知道了
      </Button>
    </div>
  );
}
