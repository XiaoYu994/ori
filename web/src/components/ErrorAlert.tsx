import { AlertCircle } from 'lucide-react';
import { APIError } from '@/lib/api-client';
import { cn } from '@/lib/cn';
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

/*
  统一错误提示组件：手绘印章红描边 + 浅红纸底，确保错误反馈与重试按钮清晰高对比；
  5xx 或显式传入时展示服务端 X-Request-ID 便于排障追踪。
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
            <div className="flex items-center gap-1 font-mono text-[11px] text-[#7f1d1d]">
              <span className="truncate">请求编号：{resolvedRequestId}</span>
              <CopyButton
                value={resolvedRequestId}
                label="复制请求编号"
                toastMessage="已复制请求编号"
                size="xs"
                className="size-5 text-[#7f1d1d] hover:bg-red-100 hover:text-[#7f1d1d]"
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
