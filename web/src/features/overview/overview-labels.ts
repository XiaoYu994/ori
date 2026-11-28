import type { LinkStatus, TagColor } from './api';

const DEVICE_LABELS: Record<string, string> = {
  desktop: '桌面端',
  mobile: '移动端',
  tablet: '平板',
  bot: '机器人 / 爬虫',
  other: '其他设备',
};

const OS_LABELS: Record<string, string> = {
  ios: 'iOS',
  android: 'Android',
  windows: 'Windows',
  macos: 'macOS',
  linux: 'Linux',
  chromeos: 'ChromeOS',
  other: '其他系统',
};

const BROWSER_LABELS: Record<string, string> = {
  wechat: '微信内浏览',
  wecom: '企业微信',
  dingtalk: '钉钉',
  lark: '飞书',
  qq: 'QQ 浏览器 / 内置',
  weibo: '微博内浏览',
  facebook: 'Facebook 内置',
  instagram: 'Instagram 内置',
  telegram: 'Telegram 内置',
  cli: '命令行工具 (CLI)',
  chrome: 'Chrome',
  safari: 'Safari',
  firefox: 'Firefox',
  edge: 'Edge',
  opera: 'Opera',
  samsung: '三星浏览器',
  vivaldi: 'Vivaldi',
  ie: 'Internet Explorer',
  android_browser: 'Android 浏览器',
  silk: 'Amazon Silk',
  yandex: 'Yandex',
  huawei: '华为浏览器',
  falkon: 'Falkon',
  nintendo: 'Nintendo 浏览器',
  other: '其他浏览器',
};

const TRIGGER_LABELS: Record<string, string> = {
  click: '直接访问',
  qr: '二维码扫码',
};

export const STATUS_LABELS: Record<LinkStatus, string> = {
  active: '活跃',
  disabled: '已停用',
  expired: '已过期',
  banned: '已封禁',
};

export const STATUS_BADGE_VARIANT: Record<
  LinkStatus,
  'success' | 'secondary' | 'warning' | 'stamp'
> = {
  active: 'success',
  disabled: 'secondary',
  expired: 'warning',
  banned: 'stamp',
};

export const TAG_COLOR_BADGE_CLASS: Record<TagColor, string> = {
  slate: 'border-ink/45 bg-paper-warm text-ink-secondary',
  yellow: 'border-ink/70 bg-hl-yellow/75 text-ink',
  mint: 'border-ink/70 bg-hl-mint/75 text-ink',
  peach: 'border-ink/70 bg-hl-peach/70 text-ink',
  sky: 'border-[#0284c7]/55 bg-[#e0f2fe] text-[#0c4a6e]',
  rose: 'border-[#e11d48]/55 bg-[#ffe4e6] text-[#881337]',
  violet: 'border-[#7c3aed]/55 bg-[#ede9fe] text-[#4c1d95]',
};

let regionDisplayNames: Intl.DisplayNames | null = null;
try {
  if (typeof Intl !== 'undefined' && typeof Intl.DisplayNames === 'function') {
    regionDisplayNames = new Intl.DisplayNames(['zh-CN'], { type: 'region' });
  }
} catch {
  regionDisplayNames = null;
}

export function formatReferrerLabel(referrer: string): string {
  if (referrer === 'direct') return '直接访问 (direct)';
  return referrer;
}

export function formatDeviceLabel(device: string): string {
  return DEVICE_LABELS[device] ?? device;
}

export function formatOSLabel(os: string): string {
  return OS_LABELS[os] ?? os;
}

export function formatBrowserLabel(browser: string): string {
  return BROWSER_LABELS[browser] ?? browser;
}

export function formatTriggerLabel(trigger: string): string {
  return TRIGGER_LABELS[trigger] ?? trigger;
}

export function formatCountryLabel(country: string): string {
  const normalized = country.trim().toUpperCase();
  if (!normalized || normalized === 'UNKNOWN') return '未知地区';
  if (regionDisplayNames) {
    try {
      const localized = regionDisplayNames.of(normalized);
      if (localized && localized !== normalized) {
        return `${localized} (${normalized})`;
      }
    } catch {
      // 非法 ISO 地区码回退原始码。
    }
  }
  return normalized;
}

export function computeChangePct(current: number, previous: number): number | undefined {
  if (previous <= 0) return undefined;
  const pct = Math.round(((current - previous) / previous) * 1000) / 10;
  return pct === 0 ? 0 : pct;
}

export function formatChangePct(pct: number | undefined): string {
  if (pct === undefined) return '暂无对比基线';
  const sign = pct > 0 ? '+' : '';
  return `${sign}${pct.toFixed(1)}%`;
}
