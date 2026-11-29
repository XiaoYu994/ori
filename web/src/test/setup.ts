import '@testing-library/jest-dom/vitest';
import { cleanup } from '@testing-library/react';
import { afterEach } from 'vitest';

function createMemoryStorage(): Storage {
  const data = new Map<string, string>();
  return {
    get length() {
      return data.size;
    },
    clear() {
      data.clear();
    },
    getItem(key: string) {
      return data.has(key) ? (data.get(key) ?? null) : null;
    },
    key(index: number) {
      return Array.from(data.keys())[index] ?? null;
    },
    removeItem(key: string) {
      data.delete(key);
    },
    setItem(key: string, value: string) {
      data.set(key, String(value));
    },
  };
}

// Node 26+ 在未传 --localstorage-file 时会把 globalThis.localStorage 暴露为返回 undefined 的 getter，
// 导致 jsdom 的 Storage 未绑定；在 setup 中兜底绑定合规 Storage 实现并保持每个用例间自动清空。
function ensureLocalStorage(): Storage | undefined {
  if (typeof window !== 'undefined' && typeof window.localStorage?.clear === 'function') {
    if (typeof globalThis.localStorage?.clear !== 'function') {
      Object.defineProperty(globalThis, 'localStorage', {
        value: window.localStorage,
        configurable: true,
        writable: true,
      });
    }
    return window.localStorage;
  }
  const fallback = createMemoryStorage();
  Object.defineProperty(globalThis, 'localStorage', {
    value: fallback,
    configurable: true,
    writable: true,
  });
  if (typeof window !== 'undefined') {
    Object.defineProperty(window, 'localStorage', {
      value: fallback,
      configurable: true,
      writable: true,
    });
  }
  return fallback;
}

ensureLocalStorage();

if (typeof globalThis.ResizeObserver === 'undefined') {
  globalThis.ResizeObserver = class ResizeObserver {
    observe() {}
    unobserve() {}
    disconnect() {}
  };
}

if (typeof Element !== 'undefined') {
  if (!Element.prototype.scrollIntoView) {
    Element.prototype.scrollIntoView = () => {};
  }
  if (!Element.prototype.hasPointerCapture) {
    Element.prototype.hasPointerCapture = () => false;
  }
  if (!Element.prototype.setPointerCapture) {
    Element.prototype.setPointerCapture = () => {};
  }
  if (!Element.prototype.releasePointerCapture) {
    Element.prototype.releasePointerCapture = () => {};
  }
}

// 每个测试结束后自动卸载 React 树与本地偏好，防止不同用例的 DOM 与状态互相污染。
afterEach(() => {
  cleanup();
  globalThis.localStorage?.clear();
});
