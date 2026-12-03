import { describe, expect, it } from 'vitest';
import { ERROR_CODE_MESSAGES, translateAPIError } from './error-messages';
import { isoToLocalDatetime } from './format';
import {
  buildShortUrl,
  formatShortLabel,
  isExactShortCode,
  isValidCustomSlug,
  splitShortLabel,
} from './short-url';

describe('error-messages & short-url helpers', () => {
  it('translates structured ErrorCode accurately without same-status misrouting', () => {
    expect(translateAPIError('link quota exceeded', 403, 'LINK_QUOTA_EXCEEDED')).toContain(
      '本月短链创建配额已用完',
    );
    expect(translateAPIError('link is banned', 403, 'LINK_BANNED')).toContain('封禁');

    // 同为 409 状态码的不同业务冲突必须返回截然不同的精确中文提示。
    expect(translateAPIError('link version conflict', 409, 'LINK_VERSION_CONFLICT')).toContain(
      '拉取最新内容',
    );
    expect(translateAPIError('tag name already exists', 409, 'TAG_CONFLICT')).toContain('同名标签');
    expect(translateAPIError('identity already bound', 409, 'IDENTITY_ALREADY_BOUND')).toContain(
      '其他账号',
    );
    expect(translateAPIError('in progress', 409, 'IDEMPOTENCY_IN_PROGRESS')).toContain(
      '正在处理中',
    );
    expect(translateAPIError('reused key', 422, 'IDEMPOTENCY_KEY_REUSED')).toContain(
      '已绑定其他提交内容',
    );

    expect(
      translateAPIError('organization must have at least one owner', 409, 'LAST_OWNER_REQUIRED'),
    ).toContain('至少需要保留一位所有者');
    expect(
      translateAPIError('invitation is invalid or unavailable', 404, 'INVITATION_INVALID'),
    ).toContain('无效');
    expect(translateAPIError('invitation has expired', 410, 'INVITATION_EXPIRED')).toContain(
      '已过期',
    );
    expect(
      translateAPIError(
        'invitation email does not match your verified account email',
        403,
        'INVITATION_EMAIL_MISMATCH',
      ),
    ).toContain('已验证邮箱');
    expect(translateAPIError('otp rate limit exceeded', 429, 'OTP_RATE_LIMITED')).toContain(
      '发码次数已达上限',
    );

    // 所有 ErrorCode 均须有非空中文翻译。
    for (const [code, msg] of Object.entries(ERROR_CODE_MESSAGES)) {
      expect(msg.trim(), `empty translation for ${code}`).not.toBe('');
    }
  });

  it('falls back cleanly on client parse errors, network failures, and unknown HTTP statuses', () => {
    expect(translateAPIError('invalid response format', 200)).toContain('无法解析的响应');
    expect(translateAPIError('Failed to fetch')).toContain('网络连接失败');
    expect(translateAPIError('unknown error', 429)).toContain('操作过于频繁');
    expect(translateAPIError('unknown error', 422)).toContain('已有幂等请求不一致');
  });

  it('builds public short URLs using PUBLIC_BASE_URL when configured', () => {
    expect(buildShortUrl('AbC123xy', 'https://s.example.com/')).toBe(
      'https://s.example.com/r/AbC123xy',
    );
    expect(buildShortUrl('launch', 'https://s.example.com/', 'go.acme.com')).toBe(
      'https://go.acme.com/launch',
    );
    expect(splitShortLabel('launch', 'https://s.example.com', 'go.acme.com')).toEqual({
      prefix: 'go.acme.com/',
      code: 'launch',
    });
    expect(formatShortLabel('AbC123xy', 'https://s.example.com')).toBe('s.example.com/r/AbC123xy');
    expect(formatShortLabel('launch', 'https://s.example.com', 'go.acme.com')).toBe(
      'go.acme.com/launch',
    );
    expect(formatShortLabel('AbC123xy')).toBe('/r/AbC123xy');
    expect(isExactShortCode('AbC123xy')).toBe(true);
    expect(isExactShortCode('too-short')).toBe(false);
    expect(isValidCustomSlug('launch-2026_v1')).toBe(true);
    expect(isValidCustomSlug('ab')).toBe(false);
    expect(isValidCustomSlug('-bad-slug')).toBe(false);
    expect(isValidCustomSlug('bad-slug_')).toBe(false);
    expect(isValidCustomSlug('api')).toBe(false);
    expect(isValidCustomSlug('Login')).toBe(false);
  });

  it('converts ISO timestamps to datetime-local input values', () => {
    expect(isoToLocalDatetime(undefined)).toBe('');
    expect(isoToLocalDatetime('not-a-date')).toBe('');
    expect(isoToLocalDatetime('2026-12-01T00:00:00Z')).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/);
  });
});
