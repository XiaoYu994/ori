import type { FieldValues, Path, UseFormSetError } from 'react-hook-form';
import { APIError, getErrorMessage } from './api-client';

const utf8Encoder = new TextEncoder();

export function utf8ByteLength(raw: string): number {
  return utf8Encoder.encode(raw).length;
}

export function hasControlChars(raw: string): boolean {
  for (let i = 0; i < raw.length; i += 1) {
    const code = raw.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return true;
  }
  return false;
}

/*
  优先把服务端带 details.field 的错误回填到 React Hook Form 具体字段，
  仅当错误未定位到当前表单字段时返回顶部通用提示文案，交由 formError / ErrorAlert 展示。
*/
export function applyServerFieldError<T extends FieldValues>(
  err: unknown,
  setError: UseFormSetError<T>,
  allowedFields: ReadonlyArray<Path<T>>,
): string | null {
  if (err instanceof APIError && err.field) {
    const field = err.field as Path<T>;
    if (allowedFields.includes(field)) {
      setError(field, { type: 'server', message: err.message });
      return null;
    }
  }
  return getErrorMessage(err);
}
