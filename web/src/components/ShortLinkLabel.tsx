import { cn } from '@/lib/cn';
import { splitShortLabel } from '@/lib/short-url';

interface ShortLinkLabelProps {
  code: string;
  publicBaseUrl?: string;
  domainHost?: string;
  className?: string;
  prefixClassName?: string;
  codeClassName?: string;
}

/*
  视觉上弱化域名前缀（并在窄宽时优先截断前缀）而突出末尾短码主体，
  同时通过 sr-only 保留完整连续文本，确保屏幕阅读器与文本检索不会把前缀和短码拆断。
*/
export function ShortLinkLabel({
  code,
  publicBaseUrl,
  domainHost,
  className,
  prefixClassName,
  codeClassName,
}: ShortLinkLabelProps) {
  const parts = splitShortLabel(code, publicBaseUrl, domainHost);
  const full = `${parts.prefix}${parts.code}`;

  return (
    <span className={cn('inline-flex max-w-full min-w-0 items-baseline font-mono', className)}>
      <span className="sr-only select-none">{full}</span>
      <span
        aria-hidden="true"
        className={cn('truncate font-normal text-muted-foreground', prefixClassName)}
      >
        {parts.prefix}
      </span>
      <span aria-hidden="true" className={cn('shrink-0 font-bold text-ink', codeClassName)}>
        {parts.code}
      </span>
    </span>
  );
}
