export const DIAL_CODES = [
  { value: '+86', label: '+86' },
  { value: '+852', label: '+852' },
  { value: '+853', label: '+853' },
  { value: '+886', label: '+886' },
  { value: '+1', label: '+1' },
  { value: '+81', label: '+81' },
  { value: '+44', label: '+44' },
  { value: '+65', label: '+65' },
] as const;

export function normalizePhoneInput(dialCode: string, raw: string): string {
  const compact = raw.trim().replace(/[\s-]/g, '');
  if (!compact) return '';
  if (compact.startsWith('+')) {
    return compact;
  }
  const digits = compact.replace(/\D/g, '');
  return digits ? `${dialCode}${digits}` : '';
}

export function normalizeEmailDraft(raw: string): string {
  return raw.trim().toLowerCase();
}

export function isBasicEmail(email: string): boolean {
  return /^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email);
}
