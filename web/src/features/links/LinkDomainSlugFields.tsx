import { Globe } from 'lucide-react';
import type { UseFormRegisterReturn } from 'react-hook-form';
import { Input, Label } from '@/components/ui/input';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select';
import type { CustomDomain } from '@/features/domains/api';
import { extractHost } from '@/lib/format';

interface LinkDomainSlugFieldsProps {
  verifiedDomains: CustomDomain[];
  selectedDomainId: number | undefined;
  onDomainChange: (id: number | undefined) => void;
  publicBaseUrl?: string;
  slugInputProps: UseFormRegisterReturn<'code'>;
  slugError?: string;
  disabled?: boolean;
}

export function LinkDomainSlugFields({
  verifiedDomains,
  selectedDomainId,
  onDomainChange,
  publicBaseUrl,
  slugInputProps,
  slugError,
  disabled = false,
}: LinkDomainSlugFieldsProps) {
  const selectedDomain = verifiedDomains.find((d) => d.id === selectedDomainId);
  const defaultHost = publicBaseUrl ? extractHost(publicBaseUrl) : '';
  const slugPrefix = selectedDomain
    ? `${selectedDomain.host}/`
    : defaultHost
      ? `${defaultHost}/r/`
      : '/r/';

  return (
    <div className="space-y-3">
      {verifiedDomains.length > 0 && (
        <div className="space-y-1.5">
          <Label htmlFor="link-domain" className="inline-flex items-center gap-1.5">
            <Globe className="size-3.5 text-ink-secondary" />
            短链域名
          </Label>
          <Select
            value={selectedDomainId !== undefined ? String(selectedDomainId) : 'default'}
            onValueChange={(next) => {
              onDomainChange(next === 'default' ? undefined : Number(next));
            }}
            disabled={disabled}
          >
            <SelectTrigger id="link-domain" aria-label="短链域名" className="w-full font-mono">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="default">
                {defaultHost ? `${defaultHost}（平台默认域名）` : '平台默认域名（/r/*）'}
              </SelectItem>
              {verifiedDomains.map((dom) => (
                <SelectItem key={dom.id} value={String(dom.id)}>
                  {dom.host}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
      )}

      <div className="space-y-1.5">
        <Label htmlFor="link-slug">自定义短码（可选）</Label>
        <div className="flex items-stretch overflow-hidden rounded-lg border-[1.25px] border-ink bg-card focus-within:ring-2 focus-within:ring-ink">
          <span
            className="inline-flex max-w-[48%] shrink-0 items-center truncate border-r border-ink/25 bg-paper-warm/70 px-2.5 font-mono text-xs text-ink-secondary"
            title={slugPrefix}
          >
            {slugPrefix}
          </span>
          <Input
            id="link-slug"
            type="text"
            placeholder="留空则自动生成 8 位随机短码"
            disabled={disabled}
            aria-invalid={Boolean(slugError)}
            className="h-9 min-w-0 flex-1 rounded-none border-0 font-mono shadow-none focus-visible:ring-0"
            {...slugInputProps}
          />
        </div>
        {slugError && (
          <p role="alert" className="text-xs font-medium text-stamp-red">
            {slugError}
          </p>
        )}
      </div>
    </div>
  );
}
