import { MAX_RETURN_TO_BYTES } from '@/lib/constants';
import { hasControlChars, utf8ByteLength } from '@/lib/form-helpers';

function hasSafePercentEscapes(pathPart: string): boolean {
  for (let i = 0; i < pathPart.length; i++) {
    if (pathPart[i] !== '%') continue;
    if (i + 2 >= pathPart.length) return false;
    const hex = pathPart.slice(i + 1, i + 3);
    if (!/^[0-9a-fA-F]{2}$/.test(hex)) return false;
    const b = Number.parseInt(hex, 16);
    if (
      b < 0x20 ||
      b === 0x7f ||
      b === 0x2f ||
      b === 0x5c ||
      b === 0x2e ||
      b === 0x25 ||
      b === 0x23
    ) {
      return false;
    }
    i += 2;
  }
  return true;
}

function cleanPathSegments(pathPart: string): string {
  const segments: string[] = [];
  for (const seg of pathPart.split('/')) {
    if (seg === '' || seg === '.') continue;
    if (seg === '..') {
      segments.pop();
      continue;
    }
    segments.push(seg);
  }
  return '/' + segments.join('/');
}

function isBlockedReturnToPath(cleanPath: string): boolean {
  const lower = cleanPath.toLowerCase();
  return (
    lower === '/api' ||
    lower.startsWith('/api/') ||
    lower === '/r' ||
    lower.startsWith('/r/') ||
    lower === '/login' ||
    lower.startsWith('/login/')
  );
}

/*
  sanitizeReturnTo 校验并规范化登录成功后的站内回跳路径，与后端 console.ValidateReturnTo 保持同构：
  限制 UTF-8 字节上限（256 字节），拒绝协议相对路径（//）、反斜杠、控制字符、fragment（#）与危险百分号编码，
  并在解码与清理 .. 段后大小写不敏感地禁止落入 /api、/r 或 /login。
*/
export function sanitizeReturnTo(raw: string | null): string {
  if (!raw || utf8ByteLength(raw) > MAX_RETURN_TO_BYTES) return '/';
  if (!raw.startsWith('/') || raw.startsWith('//') || raw.includes('\\') || raw.includes('#')) {
    return '/';
  }
  if (hasControlChars(raw)) return '/';

  const queryIdx = raw.indexOf('?');
  const pathPart = queryIdx >= 0 ? raw.slice(0, queryIdx) : raw;
  const queryPart = queryIdx >= 0 ? raw.slice(queryIdx) : '';

  if (!hasSafePercentEscapes(pathPart)) return '/';

  let unescaped: string;
  try {
    unescaped = decodeURIComponent(pathPart);
  } catch {
    return '/';
  }
  if (
    unescaped.startsWith('//') ||
    unescaped.includes('\\') ||
    unescaped.includes('#') ||
    hasControlChars(unescaped)
  ) {
    return '/';
  }

  const cleanPath = cleanPathSegments(pathPart);
  const cleanUnescaped = cleanPathSegments(unescaped);
  if (isBlockedReturnToPath(cleanPath) || isBlockedReturnToPath(cleanUnescaped)) {
    return '/';
  }
  return cleanPath + queryPart;
}
