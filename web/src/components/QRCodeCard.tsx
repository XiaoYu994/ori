import { useEffect, useState } from 'react';
import { Download, RefreshCw } from 'lucide-react';
import QRCode from 'qrcode';
import { Button } from './ui/button';
import { Skeleton } from './ui/skeleton';

interface QRCodeCardProps {
  url: string;
  code: string;
}

/*
  纯本地离线生成短链二维码（零第三方图片请求），并支持一键下载 PNG。
*/
export function QRCodeCard({ url, code }: QRCodeCardProps) {
  const [qrState, setQrState] = useState<{
    url: string;
    dataUrl: string | null;
    failed: boolean;
  } | null>(null);
  const [retryNonce, setRetryNonce] = useState(0);

  useEffect(() => {
    let active = true;
    QRCode.toDataURL(url, {
      width: 220,
      margin: 2,
      color: { dark: '#1f1e1b', light: '#ffffff' },
    })
      .then((res) => {
        if (active) {
          setQrState({ url, dataUrl: res, failed: false });
        }
      })
      .catch(() => {
        if (active) {
          setQrState({ url, dataUrl: null, failed: true });
        }
      });
    return () => {
      active = false;
    };
  }, [url, retryNonce]);

  const dataUrl = qrState?.url === url ? qrState.dataUrl : null;
  const failed = qrState?.url === url ? qrState.failed : false;

  function handleDownload() {
    if (!dataUrl) return;
    const a = document.createElement('a');
    a.href = dataUrl;
    a.download = `ori-${code}.png`;
    a.click();
  }

  return (
    <div className="flex flex-col items-center gap-3 rounded-xl border-[1.25px] border-dashed border-ink/55 bg-paper-warm/50 p-4">
      {failed ? (
        <div className="flex size-44 flex-col items-center justify-center gap-2 rounded-xl border-[1.25px] border-ink bg-card px-3 text-center text-xs text-muted-foreground">
          <span>二维码生成失败</span>
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="h-7 px-2.5 text-xs text-ink"
            onClick={() => setRetryNonce((n) => n + 1)}
          >
            <RefreshCw className="size-3" />
            重试生成
          </Button>
        </div>
      ) : dataUrl ? (
        <div className="relative rounded-xl border-[1.5px] border-ink bg-card p-2 ink-shadow-sm">
          <img src={dataUrl} alt={`短链 ${code} 二维码`} className="size-40 rounded-md" />
        </div>
      ) : (
        <Skeleton className="size-44 rounded-xl" />
      )}
      <Button variant="outline" size="sm" disabled={!dataUrl} onClick={handleDownload}>
        <Download className="size-3.5" />
        下载 PNG 二维码
      </Button>
    </div>
  );
}
