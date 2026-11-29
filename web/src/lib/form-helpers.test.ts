import { describe, expect, it, vi } from 'vitest';
import type { UseFormSetError } from 'react-hook-form';
import { APIError } from './api-client';
import { applyServerFieldError, hasControlChars, utf8ByteLength } from './form-helpers';

describe('form-helpers', () => {
  it('computes UTF-8 byte length accurately for multibyte characters', () => {
    expect(utf8ByteLength('abc')).toBe(3);
    expect(utf8ByteLength('中文')).toBe(6);
  });

  it('detects ASCII control characters cleanly', () => {
    expect(hasControlChars('hello world')).toBe(false);
    expect(hasControlChars('hello\nworld')).toBe(true);
    expect(hasControlChars('bad\x7f')).toBe(true);
  });

  it('binds server details.field onto RHF setError when allowed and falls back otherwise', () => {
    const setError = vi.fn() as unknown as UseFormSetError<{ url: string; title: string }>;

    const fieldErr = new APIError(400, 'invalid url', {
      code: 'INVALID_URL',
      details: { field: 'url' },
    });
    expect(applyServerFieldError(fieldErr, setError, ['url', 'title'])).toBeNull();
    expect(setError).toHaveBeenCalledWith('url', {
      type: 'server',
      message: '请输入有效的 http 或 https 链接地址',
    });

    const otherErr = new APIError(403, 'link quota exceeded', { code: 'LINK_QUOTA_EXCEEDED' });
    const formErr = applyServerFieldError(otherErr, setError, ['url', 'title']);
    expect(formErr?.error).toBe(otherErr);
    expect(formErr?.message).toContain('本月短链创建配额已用完');
  });
});
