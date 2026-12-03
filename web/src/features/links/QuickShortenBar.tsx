import { type FormEvent, type Ref, useImperativeHandle, useRef, useState } from 'react';
import { CornerDownLeft, Send, Sparkles, X } from 'lucide-react';
import { toast } from 'sonner';
import { CopyButton } from '@/components/CopyButton';
import { CourierCat } from '@/components/CourierCat';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Button } from '@/components/ui/button';
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { copyToClipboard } from '@/lib/format';
import { buildShortUrl, formatShortLabel } from '@/lib/short-url';
import { useDraftIdempotencyKey } from '@/lib/use-idempotency-key';
import { type AdminLink, useCreateLink } from './api';

type QuickPreset = 'never' | '24h' | '7d';

const QUICK_PRESETS: ReadonlyArray<{ id: QuickPreset; label: string }> = [
  { id: 'never', label: '永不过期' },
  { id: '24h', label: '24h' },
  { id: '7d', label: '7天' },
];

export interface QuickShortenBarHandle {
  fillUrl: (url: string) => void;
}

interface QuickShortenBarProps {
  ref?: Ref<QuickShortenBarHandle>;
  orgId: number;
  publicBaseUrl?: string;
  quotaUnavailable: boolean;
  onShowQRCode: (link: AdminLink) => void;
}

export function QuickShortenBar({
  ref,
  orgId,
  publicBaseUrl,
  quotaUnavailable,
  onShowQRCode,
}: QuickShortenBarProps) {
  const inputRef = useRef<HTMLInputElement>(null);
  const [quickUrl, setQuickUrl] = useState('');
  const [quickPreset, setQuickPreset] = useState<QuickPreset>('never');
  const [quickError, setQuickError] = useState<string | null>(null);
  const [quickCreated, setQuickCreated] = useState<AdminLink | null>(null);

  const createLink = useCreateLink(orgId);
  const quickIdem = useDraftIdempotencyKey();

  useImperativeHandle(
    ref,
    () => ({
      fillUrl(nextUrl: string) {
        setQuickUrl(nextUrl);
        setQuickError(null);
        inputRef.current?.focus();
      },
    }),
    [],
  );

  async function handleQuickShorten(e: FormEvent) {
    e.preventDefault();
    const raw = quickUrl.trim();
    if (!raw) {
      setQuickError('请输入需要缩短的 http 或 https 网址');
      return;
    }
    setQuickError(null);
    const expiresAt =
      quickPreset === '24h'
        ? new Date(Date.now() + 24 * 3600_000).toISOString()
        : quickPreset === '7d'
          ? new Date(Date.now() + 7 * 24 * 3600_000).toISOString()
          : undefined;
    try {
      const created = await createLink.mutateAsync({
        url: raw,
        ...(expiresAt ? { expires_at: expiresAt } : {}),
        idempotencyKey: quickIdem.getKey(`${raw}|${quickPreset}`),
      });
      quickIdem.reset();
      setQuickUrl('');
      setQuickCreated(created);
      const shortUrl = buildShortUrl(created.code, publicBaseUrl, created.domain_host);
      const shortLabel = formatShortLabel(created.code, undefined, created.domain_host);
      const copied = await copyToClipboard(shortUrl);
      toast.success(copied ? `已生成并复制 ${shortLabel}` : `已生成 ${shortLabel}`, {
        action: {
          label: '二维码',
          onClick: () => onShowQRCode(created),
        },
      });
    } catch (err) {
      setQuickError(getErrorMessage(err));
    }
  }

  const quickShortUrl = quickCreated
    ? buildShortUrl(quickCreated.code, publicBaseUrl, quickCreated.domain_host)
    : '';
  const showQuickHttpsHint =
    Boolean(quickUrl.trim()) &&
    !/^https?:\/\//i.test(quickUrl.trim()) &&
    /^[^\s/]+\.[^\s]+/.test(quickUrl.trim());

  return (
    <div className="hidden space-y-2 sm:block">
      <form
        onSubmit={handleQuickShorten}
        noValidate
        className={cn(
          'flex flex-col gap-2 rounded-2xl border-[1.5px] border-ink bg-card p-2 ink-shadow-sm sm:flex-row sm:items-center',
          quotaUnavailable && 'opacity-70',
        )}
      >
        <div className="flex min-w-0 flex-1 items-center gap-2 pl-2">
          <Send className="size-4 shrink-0 text-ink-secondary" />
          <input
            ref={inputRef}
            id="quick-shorten-url"
            name="quickUrl"
            type="url"
            aria-label="极速缩短长链接"
            disabled={quotaUnavailable || createLink.isPending}
            placeholder={
              quotaUnavailable
                ? '本月创建配额已不可用，暂无法创建'
                : '粘贴长链接，按 Enter 立即生成…'
            }
            value={quickUrl}
            onChange={(e) => {
              setQuickUrl(e.target.value);
              if (quickError) setQuickError(null);
            }}
            className="h-9 min-w-0 flex-1 bg-transparent text-sm text-ink placeholder:text-muted-foreground focus:outline-none disabled:cursor-not-allowed"
          />
        </div>

        <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border-soft pt-2 sm:border-t-0 sm:pt-0">
          <div
            role="group"
            aria-label="快捷有效期"
            className="inline-flex items-center rounded-lg border border-ink/40 bg-paper-warm/70 p-0.5 text-xs"
          >
            {QUICK_PRESETS.map((preset) => (
              <button
                key={preset.id}
                type="button"
                aria-pressed={quickPreset === preset.id}
                onClick={() => setQuickPreset(preset.id)}
                className={cn(
                  'cursor-pointer rounded-md px-2 py-1 font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink',
                  quickPreset === preset.id
                    ? 'border border-ink bg-card text-ink'
                    : 'text-ink-secondary hover:text-ink',
                )}
              >
                {preset.label}
              </button>
            ))}
          </div>

          <Button
            type="submit"
            size="sm"
            variant="highlight"
            disabled={quotaUnavailable || createLink.isPending}
          >
            {createLink.isPending ? '生成中…' : '立即缩短'}
            <CornerDownLeft className="size-3.5" />
          </Button>
        </div>
      </form>

      {showQuickHttpsHint && (
        <div className="flex items-center justify-between gap-2 rounded-xl border border-ink/35 bg-hl-yellow/35 px-3 py-1.5 text-xs text-ink">
          <span>网址似乎缺少协议头，是否补全为 https:// ？</span>
          <button
            type="button"
            onClick={() => setQuickUrl(`https://${quickUrl.trim()}`)}
            className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-ink bg-card px-2 py-0.5 font-medium hover:bg-hl-yellow"
          >
            <Sparkles className="size-3" />
            一键补全
          </button>
        </div>
      )}

      {quickError && <ErrorAlert compact message={quickError} />}

      {quickCreated && (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border-[1.25px] border-ink bg-hl-mint/45 px-3.5 py-2 text-xs">
          <div className="flex min-w-0 items-center gap-2">
            <CourierCat pose="toast" />
            <span className="font-medium text-ink">已生成：</span>
            <a
              href={quickShortUrl}
              target="_blank"
              rel="noreferrer"
              className="truncate font-mono font-bold text-ink underline"
            >
              {quickShortUrl}
            </a>
          </div>
          <div className="flex items-center gap-1.5">
            <CopyButton
              value={quickShortUrl}
              variant="pill"
              size="xs"
              label="复制短链"
              toastMessage={`已复制 ${quickShortUrl}`}
            />
            <Button
              size="sm"
              variant="outline"
              className="h-7 px-2 text-xs"
              onClick={() => onShowQRCode(quickCreated)}
            >
              二维码
            </Button>
            <button
              type="button"
              aria-label="收起结果提示"
              onClick={() => setQuickCreated(null)}
              className="inline-flex size-7 cursor-pointer items-center justify-center rounded-md text-ink-secondary hover:bg-card/80 hover:text-ink"
            >
              <X className="size-3.5" />
            </button>
          </div>
        </div>
      )}
    </div>
  );
}
