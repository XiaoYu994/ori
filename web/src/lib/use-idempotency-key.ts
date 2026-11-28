import { useCallback, useRef } from 'react';
import { createIdempotencyKey } from './api-client';

/*
  草稿级 Idempotency-Key 管理：
  - 同一表单内容（fingerprint 相同）在网络超时或服务端瞬断后重按提交，复用同一把键，避免重复写入或二次扣配额；
  - 用户修改了草稿内容（fingerprint 变化）或成功完成后调用 reset()，自动轮换为新键，确保新提交不会被旧缓存拦截或 422。
*/
export function useDraftIdempotencyKey() {
  const entryRef = useRef<{ fingerprint: string; key: string } | null>(null);

  const getKey = useCallback((fingerprint: string): string => {
    const current = entryRef.current;
    if (current && current.fingerprint === fingerprint) {
      return current.key;
    }
    const nextKey = createIdempotencyKey();
    entryRef.current = { fingerprint, key: nextKey };
    return nextKey;
  }, []);

  const reset = useCallback(() => {
    entryRef.current = null;
  }, []);

  return { getKey, reset };
}
