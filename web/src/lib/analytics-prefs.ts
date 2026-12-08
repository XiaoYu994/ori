const HIDE_BOTS_STORAGE_KEY = 'ori:analytics-hide-bots';

export function readHideBotsPreference(): boolean {
  try {
    return window.localStorage.getItem(HIDE_BOTS_STORAGE_KEY) === '1';
  } catch {
    return false;
  }
}

export function writeHideBotsPreference(hideBots: boolean): void {
  try {
    if (hideBots) {
      window.localStorage.setItem(HIDE_BOTS_STORAGE_KEY, '1');
    } else {
      window.localStorage.removeItem(HIDE_BOTS_STORAGE_KEY);
    }
  } catch {
    // 忽略无痕模式等存储受限环境
  }
}
