const SHORT_CODE_RE = /^[0-9A-Za-z]{8}$/;
const CUSTOM_SLUG_RE = /^[0-9A-Za-z][0-9A-Za-z_-]{1,62}[0-9A-Za-z]$/;
const RESERVED_SLUGS = new Set([
  'r',
  'api',
  'healthz',
  'readyz',
  'metrics',
  'debug',
  'internal',
  'login',
  'logout',
  'auth',
  'oauth',
  'admin',
  'console',
  'app',
  'assets',
  'static',
  'cdn-cgi',
  'orgs',
  'settings',
  'onboarding',
  'invite',
  'invitations',
]);

/*
  构造可点击、可复制、可生成二维码的完整公开短链地址：
  若绑定了自定义品牌域名（domainHost），直接输出 https://<domainHost>/<code>；
  否则优先使用后端下发的 PUBLIC_BASE_URL，单入口部署时回退当前站点 origin。
*/
export function buildShortUrl(code: string, publicBaseUrl?: string, domainHost?: string): string {
  const customHost = domainHost?.trim();
  if (customHost) {
    return `https://${customHost}/${code}`;
  }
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
  domainHost?: string,
): { prefix: string; code: string } {
  const customHost = domainHost?.trim();
  if (customHost) {
    return { prefix: `${customHost}/`, code };
  }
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

// 短链展示文案：若绑定自定义域名或配置了独立的公开域名，展示完整域名前缀让用户一眼看清最终发出去的域名。
export function formatShortLabel(
  code: string,
  publicBaseUrl?: string,
  domainHost?: string,
): string {
  const { prefix } = splitShortLabel(code, publicBaseUrl, domainHost);
  return `${prefix}${code}`;
}

export function isExactShortCode(raw: string): boolean {
  return SHORT_CODE_RE.test(raw.trim());
}

export function isValidCustomSlug(raw: string): boolean {
  const trimmed = raw.trim();
  if (!CUSTOM_SLUG_RE.test(trimmed)) return false;
  return !RESERVED_SLUGS.has(trimmed.toLowerCase());
}
