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

export interface FormError {
  message: string;
  error?: unknown;
}

export function formErrorFrom(err: unknown): FormError {
  return { message: getErrorMessage(err), error: err };
}

/*
  优先把服务端带 details.field 的错误回填到 React Hook Form 具体字段，
  仅当错误未定位到当前表单字段时返回顶部通用提示（含原始 error 以便 ErrorAlert 展示请求编号或限流倒计时）。
*/
export function applyServerFieldError<T extends FieldValues>(
  err: unknown,
  setError: UseFormSetError<T>,
  allowedFields: ReadonlyArray<Path<T>>,
): FormError | null {
  if (err instanceof APIError && err.field) {
    const field = err.field as Path<T>;
    if (allowedFields.includes(field)) {
      setError(field, { type: 'server', message: err.message });
      return null;
    }
  }
  return formErrorFrom(err);
}
