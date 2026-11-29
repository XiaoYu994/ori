import { describe, expect, it, vi } from 'vitest';
import { isoToLocalDatetime } from '@/lib/format';
import { resolveExpiration } from './expiration-helpers';

describe('resolveExpiration', () => {
  it('rejects custom expiration times in the past or at current instant', () => {
    const pastIso = new Date(Date.now() - 60 * 60_000).toISOString();
    const res = resolveExpiration({
      kind: 'custom',
      customLocal: isoToLocalDatetime(pastIso),
    });
    expect(res).toEqual({ action: 'error', message: '过期时间必须晚于当前时刻' });
  });

  it('accepts custom expiration times strictly in the future', () => {
    const futureIso = new Date(Date.now() + 2 * 60 * 60_000).toISOString();
    const res = resolveExpiration({
      kind: 'custom',
      customLocal: isoToLocalDatetime(futureIso),
    });
    expect(res.action).toBe('set');
  });

  it('recomputes a stale preset relative to the submit timestamp', () => {
    vi.useFakeTimers();
    try {
      const base = new Date('2026-11-29T10:00:00Z');
      vi.setSystemTime(base);
      const staleIso = new Date(base.getTime() - 10_000).toISOString();
      const res = resolveExpiration({
        kind: 'preset',
        presetHours: 24,
        iso: staleIso,
        customLocal: '',
      });
      expect(res).toEqual({
        action: 'set',
        iso: new Date(base.getTime() + 24 * 3600_000).toISOString(),
      });
    } finally {
      vi.useRealTimers();
    }
  });
});
