const SHORT_CODE_RE = /^[0-9A-Za-z]{8}$/;

/*
  构造可点击、可复制、可生成二维码的完整公开短链地址：
  优先使用后端下发的 PUBLIC_BASE_URL（避免 console 与 redirector 分端口/分域名时点开 404）；
  单入口反向代理部署（未配置 PUBLIC_BASE_URL）时自动回退到当前站点 origin。
*/
export function buildShortUrl(code: string, publicBaseUrl?: string): string {
  const base = (publicBaseUrl?.trim() || window.location.origin).replace(/\/+$/, '');
  return `${base}/r/${code}`;
}

// 为二维码编码 URL 追加 ?qr=1 标识，redirector 据此记录扫码触发来源，同时不修改页面展示和复制文本。
export function appendQRMarker(shortUrl: string): string {
  try {
    const u = new URL(shortUrl);
    u.searchParams.set('qr', '1');
    return u.toString();
  } catch {
    return `${shortUrl}${shortUrl.includes('?') ? '&' : '?'}qr=1`;
  }
}

// 拆分短链展示文案为「弱化域名前缀 + 突出短码」，便于列表中高对比扫描短码同时保留完整环境信息。
export function splitShortLabel(
  code: string,
  publicBaseUrl?: string,
): { prefix: string; code: string } {
  if (!publicBaseUrl?.trim()) {
    return { prefix: '/r/', code };
  }
  try {
    const u = new URL(publicBaseUrl);
    return { prefix: `${u.host}/r/`, code };
  } catch {
    return { prefix: '/r/', code };
  }
}

// 短链展示文案：若配置了独立的公开域名，展示 host/r/code 让用户一眼看清最终发出去的域名。
export function formatShortLabel(code: string, publicBaseUrl?: string): string {
  const { prefix } = splitShortLabel(code, publicBaseUrl);
  return `${prefix}${code}`;
}

export function isExactShortCode(raw: string): boolean {
  return SHORT_CODE_RE.test(raw.trim());
}
