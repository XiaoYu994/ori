const CHANNEL_NAME = 'ori:auth';
const STORAGE_KEY = 'ori:auth-logout-ts';

const TAB_ID =
  typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
    ? crypto.randomUUID()
    : `${Date.now()}-${Math.random().toString(36).slice(2)}`;

interface AuthBroadcastMessage {
  type: 'logout';
  source?: string;
}

/*
  跨标签页会话登出广播：
  同源标签页退出或切换账号时，通知其余工作台标签页清空本地 Query 缓存并回到登录页；
  携带当前标签页标识避免本页登出流程自触发重复提示。
*/
export function broadcastAuthLogout(): void {
  try {
    if (typeof BroadcastChannel !== 'undefined') {
      const ch = new BroadcastChannel(CHANNEL_NAME);
      ch.postMessage({ type: 'logout', source: TAB_ID } satisfies AuthBroadcastMessage);
      ch.close();
    }
  } catch {
    // 忽略沙盒或受限浏览器环境下的广播异常
  }
  try {
    window.localStorage.setItem(STORAGE_KEY, String(Date.now()));
  } catch {
    // 忽略隐私模式禁用 localStorage 的场景
  }
}

export function subscribeAuthLogout(onLogout: () => void): () => void {
  let channel: BroadcastChannel | null = null;
  let lastHandledAt = 0;

  const notifyOnce = () => {
    const now = Date.now();
    if (now - lastHandledAt < 500) return;
    lastHandledAt = now;
    onLogout();
  };

  try {
    if (typeof BroadcastChannel !== 'undefined') {
      channel = new BroadcastChannel(CHANNEL_NAME);
      channel.addEventListener('message', (event: MessageEvent<unknown>) => {
        if (
          event.data &&
          typeof event.data === 'object' &&
          'type' in event.data &&
          (event.data as AuthBroadcastMessage).type === 'logout' &&
          (event.data as AuthBroadcastMessage).source !== TAB_ID
        ) {
          notifyOnce();
        }
      });
    }
  } catch {
    channel = null;
  }

  const onStorage = (event: StorageEvent) => {
    if (event.key === STORAGE_KEY && event.newValue) {
      notifyOnce();
    }
  };
  window.addEventListener('storage', onStorage);

  return () => {
    window.removeEventListener('storage', onStorage);
    try {
      channel?.close();
    } catch {
      // 忽略关闭异常
    }
  };
}
