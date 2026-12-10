import { type FormEvent, type Ref, useImperativeHandle, useRef, useState } from 'react';
import { CornerDownLeft, Globe, Send, Sparkles, X } from 'lucide-react';
import { toast } from 'sonner';
import { CopyButton } from '@/components/CopyButton';
import { CourierCat } from '@/components/CourierCat';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Button } from '@/components/ui/button';
import { SegmentedControl } from '@/components/ui/segmented-control';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select';
import type { CustomDomain } from '@/features/domains/api';
import { cn } from '@/lib/cn';
import { type FormError, formErrorFrom } from '@/lib/form-helpers';
import { copyToClipboard, extractHost } from '@/lib/format';
import { buildShortUrl, formatShortLabel } from '@/lib/short-url';
import { useDraftIdempotencyKey } from '@/lib/use-idempotency-key';
import { type AdminLink, useCreateLink } from './api';

type QuickPreset = 'never' | '24h' | '7d';

const QUICK_PRESET_OPTIONS: ReadonlyArray<{ value: QuickPreset; label: string }> = [
  { value: 'never', label: '永不过期' },
  { value: '24h', label: '24h' },
  { value: '7d', label: '7天' },
];

export interface QuickShortenBarHandle {
  fillUrl: (url: string) => void;
}

interface QuickShortenBarProps {
  ref?: Ref<QuickShortenBarHandle>;
  orgId: number;
  publicBaseUrl?: string;
  verifiedDomains?: CustomDomain[];
  quotaUnavailable: boolean;
  onShowQRCode: (link: AdminLink) => void;
}

export function QuickShortenBar({
  ref,
  orgId,
  publicBaseUrl,
  verifiedDomains = [],
  quotaUnavailable,
  onShowQRCode,
}: QuickShortenBarProps) {
  const inputRef = useRef<HTMLInputElement>(null);
  const [quickUrl, setQuickUrl] = useState('');
  const [quickPreset, setQuickPreset] = useState<QuickPreset>('never');
  const [selectedDomainId, setSelectedDomainId] = useState<number | undefined>(undefined);
  const [quickError, setQuickError] = useState<FormError | null>(null);
  const [quickCreated, setQuickCreated] = useState<AdminLink | null>(null);
  const cachedExpiryRef = useRef<{ draftFingerprint: string; expiresAt: string } | null>(null);

  const createLink = useCreateLink(orgId);
  const quickIdem = useDraftIdempotencyKey();

  const activeDomainId =
    selectedDomainId !== undefined && verifiedDomains.some((d) => d.id === selectedDomainId)
      ? selectedDomainId
      : undefined;
  const defaultHost = publicBaseUrl ? extractHost(publicBaseUrl) : '';

  useImperativeHandle(
    ref,
    () => ({
      fillUrl(nextUrl: string) {
        setQuickUrl(nextUrl);
        setQuickError(null);
        cachedExpiryRef.current = null;
        inputRef.current?.focus();
      },
    }),
    [],
  );

  // 同一草稿与快捷有效期重试时复用相同的 expires_at，避免重算毫秒时间戳与原 Idempotency-Key 冲突触发 422。
  function resolveQuickExpiresAt(
    raw: string,
    preset: QuickPreset,
    domainId: number | undefined,
  ): string | undefined {
    if (preset === 'never') {
      cachedExpiryRef.current = null;
      return undefined;
    }
    const draftFingerprint = `${raw}|${preset}|${domainId ?? 'default'}`;
    const cached = cachedExpiryRef.current;
    if (cached && cached.draftFingerprint === draftFingerprint) {
      const cachedMs = Date.parse(cached.expiresAt);
      if (!Number.isNaN(cachedMs) && cachedMs > Date.now()) {
        return cached.expiresAt;
      }
    }
    const offsetMs = preset === '24h' ? 24 * 3600_000 : 7 * 24 * 3600_000;
    const nextIso = new Date(Date.now() + offsetMs).toISOString();
    cachedExpiryRef.current = { draftFingerprint, expiresAt: nextIso };
    return nextIso;
  }

  async function handleQuickShorten(e: FormEvent) {
    e.preventDefault();
    const raw = quickUrl.trim();
    if (!raw) {
      setQuickError({ message: '请输入需要缩短的 http 或 https 网址' });
      return;
    }
    setQuickError(null);
    const expiresAt = resolveQuickExpiresAt(raw, quickPreset, activeDomainId);
    const reqBody = {
      url: raw,
      ...(activeDomainId !== undefined ? { domain_id: activeDomainId } : {}),
      ...(expiresAt ? { expires_at: expiresAt } : {}),
    };
    try {
      const created = await createLink.mutateAsync({
        ...reqBody,
        idempotencyKey: quickIdem.getKey(JSON.stringify(reqBody)),
      });
      quickIdem.reset();
      cachedExpiryRef.current = null;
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
      setQuickError(formErrorFrom(err));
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
              cachedExpiryRef.current = null;
              if (quickError) setQuickError(null);
            }}
            className="h-9 min-w-0 flex-1 bg-transparent text-sm text-ink placeholder:text-muted-foreground focus:outline-none disabled:cursor-not-allowed"
          />
        </div>

        <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border-soft pt-2 sm:border-t-0 sm:pt-0">
          {verifiedDomains.length > 0 && (
            <Select
              value={activeDomainId !== undefined ? String(activeDomainId) : 'default'}
              disabled={quotaUnavailable || createLink.isPending}
              onValueChange={(next) => {
                setSelectedDomainId(next === 'default' ? undefined : Number(next));
                cachedExpiryRef.current = null;
              }}
            >
              <SelectTrigger
                aria-label="极速缩短域名"
                className="h-8 max-w-[170px] px-2.5 font-mono text-xs"
              >
                <Globe className="size-3.5 shrink-0 text-ink-secondary" />
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="default" className="font-mono text-xs">
                  {defaultHost || '平台默认域'}
                </SelectItem>
                {verifiedDomains.map((dom) => (
                  <SelectItem key={dom.id} value={String(dom.id)} className="font-mono text-xs">
                    {dom.host}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}

          <SegmentedControl<QuickPreset>
            ariaLabel="快捷有效期"
            size="sm"
            value={quickPreset}
            onChange={(next) => {
              if (next !== quickPreset) {
                setQuickPreset(next);
                cachedExpiryRef.current = null;
              }
            }}
            options={QUICK_PRESET_OPTIONS}
          />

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
            onClick={() => {
              setQuickUrl(`https://${quickUrl.trim()}`);
              cachedExpiryRef.current = null;
            }}
            className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-ink bg-card px-2 py-0.5 font-medium hover:bg-hl-yellow"
          >
            <Sparkles className="size-3" />
            一键补全
          </button>
        </div>
      )}

      {quickError && <ErrorAlert compact message={quickError.message} error={quickError.error} />}

      {quickCreated && (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border-[1.25px] border-ink bg-hl-mint/45 px-3.5 py-2 text-xs">
          <div className="flex min-w-0 items-center gap-2">
            <CourierCat pose="toast" />
            <span className="font-medium text-ink">已生成：</span>
            <a
              href={quickShortUrl}
              target="_blank"
              rel="noreferrer"
              title={quickShortUrl}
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
