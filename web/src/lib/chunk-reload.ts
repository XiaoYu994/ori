const CHUNK_RELOAD_STORAGE_KEY = 'ori:chunk-reload-at';
const DEFAULT_CHUNK_RELOAD_COOLDOWN_MS = 30_000;

const CHUNK_ERROR_PATTERNS = [
  'failed to fetch dynamically imported module',
  'importing a module script failed',
  'error loading dynamically imported module',
  'unable to preload css',
  'chunkloaderror',
];

export function isChunkLoadError(error: unknown): boolean {
  if (!error) return false;
  const message =
    error instanceof Error
      ? `${error.name} ${error.message}`
      : typeof error === 'string'
        ? error
        : '';
  const normalized = message.trim().toLowerCase();
  return CHUNK_ERROR_PATTERNS.some((pattern) => normalized.includes(pattern));
}

/*
  发布新版本后，旧页面缓存中的路由索引可能指向已移除的分片文件。
  通过 sessionStorage 30 秒冷却限制为“单次自动刷新”，既能无感恢复，又避免持续 404 时陷入死循环。
*/
export function reloadOnceForChunkError(cooldownMs = DEFAULT_CHUNK_RELOAD_COOLDOWN_MS): boolean {
  try {
    const raw = window.sessionStorage.getItem(CHUNK_RELOAD_STORAGE_KEY);
    const now = Date.now();
    const last = raw ? Number(raw) : 0;
    if (!Number.isFinite(last) || now - last >= cooldownMs) {
      window.sessionStorage.setItem(CHUNK_RELOAD_STORAGE_KEY, String(now));
      window.location.reload();
      return true;
    }
  } catch {
    // 隐私模式禁止 sessionStorage 时降级交由 ErrorBoundary 展示手动刷新引导。
  }
  return false;
}
