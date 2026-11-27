const LAST_ORG_STORAGE_KEY = 'shortlink_last_org_id';

export function getLastOrgId(): number | null {
  try {
    const raw = window.localStorage.getItem(LAST_ORG_STORAGE_KEY);
    if (!raw) return null;
    const id = Number(raw);
    return Number.isInteger(id) && id > 0 ? id : null;
  } catch {
    return null;
  }
}

export function setLastOrgId(id: number | null): void {
  try {
    if (id === null) {
      window.localStorage.removeItem(LAST_ORG_STORAGE_KEY);
    } else {
      window.localStorage.setItem(LAST_ORG_STORAGE_KEY, String(id));
    }
  } catch {
    // 隐私模式禁用 localStorage 时静默忽略，路由参数本身仍可正常工作。
  }
}
