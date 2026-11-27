import { MAX_RETURN_TO_BYTES } from '@/lib/constants';

const utf8Encoder = new TextEncoder();

/*
  sanitizeReturnTo 校验并规范化登录成功后的站内回跳路径，与后端 authhandler/oauthmethod 保持同构：
  限制 UTF-8 字节上限（256 字节），拒绝协议相对路径（//）、反斜杠、控制字符，
  并在清理 .. 段后禁止落入 /api、/r 或 /login。
*/
export function sanitizeReturnTo(raw: string | null): string {
  if (!raw || utf8Encoder.encode(raw).length > MAX_RETURN_TO_BYTES) return '/';
  if (!raw.startsWith('/') || raw.startsWith('//') || raw.includes('\\')) return '/';
  for (let i = 0; i < raw.length; i++) {
    const code = raw.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return '/';
  }
  const cutIdx = raw.search(/[?#]/);
  const pathPart = cutIdx >= 0 ? raw.slice(0, cutIdx) : raw;
  const suffixPart = cutIdx >= 0 ? raw.slice(cutIdx) : '';
  const segments: string[] = [];
  for (const seg of pathPart.split('/')) {
    if (seg === '' || seg === '.') continue;
    if (seg === '..') {
      segments.pop();
      continue;
    }
    segments.push(seg);
  }
  const cleanPath = '/' + segments.join('/');
  if (
    cleanPath === '/api' ||
    cleanPath.startsWith('/api/') ||
    cleanPath === '/r' ||
    cleanPath.startsWith('/r/') ||
    cleanPath === '/login' ||
    cleanPath.startsWith('/login/')
  ) {
    return '/';
  }
  return cleanPath + suffixPart;
}
