import { ExternalLink } from 'lucide-react';
import { CopyButton } from '@/components/CopyButton';
import { CourierCat } from '@/components/CourierCat';
import { QRCodeCard } from '@/components/QRCodeCard';
import { Button } from '@/components/ui/button';
import { DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { appendQRMarker, buildShortUrl } from '@/lib/short-url';
import type { AdminLink } from './api';
import { TagBadge } from './TagBadge';

interface LinkCreatedViewProps {
  createdLink: AdminLink;
  publicBaseUrl?: string;
  onCreateAnother: () => void;
  onClose: () => void;
}

export function LinkCreatedView({
  createdLink,
  publicBaseUrl,
  onCreateAnother,
  onClose,
}: LinkCreatedViewProps) {
  const shortUrl = buildShortUrl(createdLink.code, publicBaseUrl, createdLink.domain_host);

  return (
    <>
      <DialogHeader>
        <div className="flex items-center gap-3">
          <CourierCat pose="success" className="size-16 shrink-0" />
          <div className="space-y-1">
            <DialogTitle>短链已生成</DialogTitle>
            <DialogDescription>复制短链或下载二维码即可分享。</DialogDescription>
          </div>
        </div>
      </DialogHeader>

      <div className="space-y-4">
        <div className="flex items-center gap-2 rounded-xl border-[1.25px] border-ink bg-hl-mint/35 px-3 py-2.5">
          <a
            href={shortUrl}
            target="_blank"
            rel="noreferrer"
            data-testid="created-short-url"
            title={shortUrl}
            className="min-w-0 flex-1 truncate font-mono text-sm font-bold text-ink hover:underline"
          >
            {shortUrl}
          </a>
          <ExternalLink className="size-3.5 shrink-0 text-ink-secondary" />
          <CopyButton
            value={shortUrl}
            variant="pill"
            size="sm"
            label="复制短链"
            toastMessage={`已复制 ${shortUrl}`}
          />
        </div>

        {createdLink.tags && createdLink.tags.length > 0 && (
          <div className="flex flex-wrap items-center gap-1.5">
            {createdLink.tags.map((tag) => (
              <TagBadge key={tag.id} tag={tag} size="sm" />
            ))}
          </div>
        )}

        <QRCodeCard url={appendQRMarker(shortUrl)} code={createdLink.code} />
      </div>

      <DialogFooter>
        <Button type="button" variant="outline" onClick={onCreateAnother}>
          继续创建下一条
        </Button>
        <Button type="button" variant="highlight" onClick={onClose}>
          完成
        </Button>
      </DialogFooter>
    </>
  );
}
