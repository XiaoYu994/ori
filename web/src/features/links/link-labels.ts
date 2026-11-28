const BAN_REASON_LABELS: Record<string, string> = {
  phishing: '钓鱼风险',
  malware: '恶意软件',
  adult: '违规色情',
  gambling: '涉赌风险',
  drugs: '违禁药品',
  spam: '垃圾推广',
  other: '违规内容',
};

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

let regionDisplayNames: Intl.DisplayNames | null = null;
try {
  if (typeof Intl !== 'undefined' && typeof Intl.DisplayNames === 'function') {
    regionDisplayNames = new Intl.DisplayNames(['zh-CN'], { type: 'region' });
  }
} catch {
  regionDisplayNames = null;
}

export function formatBanReason(reason?: string): string {
  if (!reason) return '';
  const key = reason.trim().toLowerCase();
  return BAN_REASON_LABELS[key] ?? reason;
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
