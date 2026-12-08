import { useState } from 'react';
import { Sparkles, X } from 'lucide-react';
import { cn } from '@/lib/cn';
import { Button } from './ui/button';

interface DemoModeBannerProps {
  className?: string;
  allowedHosts?: string[];
}

/*
  公开演示模式提示横幅：
  当服务端开启 DEMO_MODE=true 时在工作台顶部提示访客支持创建短链与完整体验，
  存在沙盒白名单时一并说明仅允许指向示例白名单域名，且数据定期自动重置；可在当前页面手动收起。
*/
export function DemoModeBanner({ className, allowedHosts }: DemoModeBannerProps) {
  const [dismissed, setDismissed] = useState(false);

  if (dismissed) {
    return null;
  }

  const hostExamples =
    allowedHosts && allowedHosts.length > 0 ? allowedHosts.slice(0, 4).join('、') : '';

  return (
    <div
      role="status"
      className={cn(
        'flex items-center justify-between gap-3 rounded-xl border-[1.25px] border-ink/75 bg-hl-yellow/45 px-4 py-2 text-xs text-ink ink-shadow-sm sm:text-sm',
        className,
      )}
    >
      <div className="flex min-w-0 flex-1 items-center gap-2">
        <Sparkles className="size-4 shrink-0 text-ink" />
        <p className="min-w-0 font-medium leading-relaxed">
          {hostExamples
            ? `公开演示环境：支持创建短链与完整体验（沙盒仅开放 ${hostExamples} 等 ${allowedHosts?.length ?? 0} 个示例白名单站点），演示数据会定期重置。`
            : '公开演示环境：支持创建短链与完整体验，演示数据会定期重置，请勿提交真实敏感信息。'}
        </p>
      </div>
      <Button
        type="button"
        variant="ghost"
        size="sm"
        aria-label="收起演示提示"
        onClick={() => setDismissed(true)}
        className="h-7 shrink-0 px-2 text-xs text-ink/80 hover:bg-ink/10 hover:text-ink"
      >
        <X className="size-3.5" />
      </Button>
    </div>
  );
}
