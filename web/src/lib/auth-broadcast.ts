const CHANNEL_NAME = 'ori:auth';
const LOGOUT_STORAGE_KEY = 'ori:auth-logout-ts';
const SESSION_STORAGE_KEY = 'ori:auth-session-ts';

const TAB_ID =
  typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
    ? crypto.randomUUID()
    : `${Date.now()}-${Math.random().toString(36).slice(2)}`;

interface AuthBroadcastMessage {
  type: 'logout' | 'session-changed';
  source?: string;
}

function postAuthBroadcast(type: AuthBroadcastMessage['type'], storageKey: string): void {
  try {
    if (typeof BroadcastChannel !== 'undefined') {
      const ch = new BroadcastChannel(CHANNEL_NAME);
      ch.postMessage({ type, source: TAB_ID } satisfies AuthBroadcastMessage);
      ch.close();
    }
  } catch {
    // 忽略沙盒或受限浏览器环境下的广播异常
  }
  try {
    window.localStorage.setItem(storageKey, String(Date.now()));
  } catch {
    // 忽略隐私模式禁用 localStorage 的场景
  }
}

function subscribeAuthEvent(
  type: AuthBroadcastMessage['type'],
  storageKey: string,
  handler: () => void,
): () => void {
  let channel: BroadcastChannel | null = null;
  let lastHandledAt = 0;

  const notifyOnce = () => {
    const now = Date.now();
    if (now - lastHandledAt < 500) return;
    lastHandledAt = now;
    handler();
  };

  try {
    if (typeof BroadcastChannel !== 'undefined') {
      channel = new BroadcastChannel(CHANNEL_NAME);
      channel.addEventListener('message', (event: MessageEvent<unknown>) => {
        if (
          event.data &&
          typeof event.data === 'object' &&
          'type' in event.data &&
          (event.data as AuthBroadcastMessage).type === type &&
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
    if (event.key === storageKey && event.newValue) {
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

/*
  跨标签页会话同步广播：
  - broadcastAuthLogout：通知其余工作台标签页清空本地 Query 缓存并回到登录页；
  - broadcastAuthSessionChanged：通知其余标签页刷新 auth/me（登录切换账号、建组织或接受邀请后同步）。
*/
export function broadcastAuthLogout(): void {
  postAuthBroadcast('logout', LOGOUT_STORAGE_KEY);
}

export function subscribeAuthLogout(onLogout: () => void): () => void {
  return subscribeAuthEvent('logout', LOGOUT_STORAGE_KEY, onLogout);
}

export function broadcastAuthSessionChanged(): void {
  postAuthBroadcast('session-changed', SESSION_STORAGE_KEY);
}

export function subscribeAuthSessionChanged(onChange: () => void): () => void {
  return subscribeAuthEvent('session-changed', SESSION_STORAGE_KEY, onChange);
}
