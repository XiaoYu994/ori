import { translateAPIError } from './error-messages';

/*
  全局限流冷却窗口状态（零 UI 零业务路径耦合）：
  当任意 apiRequest 收到 429（排除已自带按钮冷却的 OTP_COOLDOWN）时开启或顺延倒计时，
  供 RateLimitBanner 通过 useSyncExternalStore 实时订阅，防止用户连续点击放大限流。
*/

export interface RateLimitErrorShape {
  readonly status: number;
  readonly code?: string;
  readonly rawMessage?: string;
  readonly message: string;
  readonly retryAfter?: number;
  readonly retryAt?: number;
}

export interface RateLimitNotice {
  readonly until: number;
  readonly retryAfter: number;
  readonly remaining: number;
  readonly code?: string;
  readonly baseMessage: string;
}

const TICK_INTERVAL_MS = 500;

let currentNotice: RateLimitNotice | null = null;
let tickTimer: ReturnType<typeof setInterval> | null = null;
const listeners = new Set<() => void>();

export function isRateLimitError(err: unknown): err is RateLimitErrorShape {
  if (!(err instanceof Error)) return false;
  const candidate = err as Partial<RateLimitErrorShape>;
  return candidate.status === 429;
}

export function getRemainingSeconds(until: number | undefined, now = Date.now()): number {
  if (!until || !Number.isFinite(until)) return 0;
  return Math.max(0, Math.ceil((until - now) / 1000));
}

function notify(): void {
  for (const listener of listeners) {
    listener();
  }
}

function stopTimer(): void {
  if (tickTimer !== null) {
    globalThis.clearInterval(tickTimer);
    tickTimer = null;
  }
}

function ensureTimer(): void {
  if (tickTimer !== null) return;
  tickTimer = globalThis.setInterval(() => {
    if (!currentNotice) {
      stopTimer();
      return;
    }
    const nextRemaining = getRemainingSeconds(currentNotice.until);
    if (nextRemaining <= 0) {
      currentNotice = null;
      stopTimer();
      notify();
      return;
    }
    if (nextRemaining !== currentNotice.remaining) {
      currentNotice = {
        ...currentNotice,
        remaining: nextRemaining,
      };
      notify();
    }
  }, TICK_INTERVAL_MS);
}

export function reportRateLimit(err: RateLimitErrorShape): void {
  if (err.status !== 429 || err.code === 'OTP_COOLDOWN') return;

  const now = Date.now();
  const retryAfter = err.retryAfter && err.retryAfter > 0 ? err.retryAfter : 1;
  const nextUntil = err.retryAt && err.retryAt > now ? err.retryAt : now + retryAfter * 1000;
  const mergedUntil = currentNotice ? Math.max(currentNotice.until, nextUntil) : nextUntil;
  const remaining = getRemainingSeconds(mergedUntil, now);
  if (remaining <= 0) return;

  const baseMessage = translateAPIError(err.rawMessage ?? err.message, 429, err.code);
  currentNotice = {
    until: mergedUntil,
    retryAfter: Math.max(currentNotice?.retryAfter ?? 0, retryAfter),
    remaining,
    code: err.code,
    baseMessage,
  };
  ensureTimer();
  notify();
}

export function dismissRateLimit(): void {
  if (currentNotice === null) return;
  currentNotice = null;
  stopTimer();
  notify();
}

export function resetRateLimit(): void {
  currentNotice = null;
  stopTimer();
  notify();
}

export function getRateLimitSnapshot(): RateLimitNotice | null {
  return currentNotice;
}

export function subscribeRateLimit(listener: () => void): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}
