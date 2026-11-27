import { type FormEvent, useEffect, useRef, useState } from 'react';
import { Mail } from 'lucide-react';
import { useNavigate } from 'react-router';
import { toast } from 'sonner';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Button } from '@/components/ui/button';
import { Input, Label } from '@/components/ui/input';
import { APIError, getErrorMessage } from '@/lib/api-client';
import { useSendEmailOTP, useVerifyEmailOTP } from './api';

function normalizeEmailDraft(raw: string): string {
  return raw.trim().toLowerCase();
}

function isBasicEmail(email: string): boolean {
  return /^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email);
}

interface EmailOTPLoginFormProps {
  id: string;
  sendCodeUrl: string;
  verifyCodeUrl: string;
  returnTo: string;
}

export function EmailOTPLoginForm({
  id,
  sendCodeUrl,
  verifyCodeUrl,
  returnTo,
}: EmailOTPLoginFormProps) {
  const navigate = useNavigate();
  const codeInputRef = useRef<HTMLInputElement>(null);
  const [email, setEmail] = useState('');
  const [code, setCode] = useState('');
  const [cooldown, setCooldown] = useState(0);
  const [expiresInSec, setExpiresInSec] = useState<number | null>(null);
  const [formError, setFormError] = useState<string | null>(null);

  const sendOTP = useSendEmailOTP();
  const verifyOTP = useVerifyEmailOTP();

  const coolingDown = cooldown > 0;
  useEffect(() => {
    if (!coolingDown) return;
    const timer = window.setInterval(() => {
      setCooldown((prev) => (prev <= 1 ? 0 : prev - 1));
    }, 1000);
    return () => window.clearInterval(timer);
  }, [coolingDown]);

  const normalizedEmail = normalizeEmailDraft(email);
  const hasBasicEmail = isBasicEmail(normalizedEmail);

  async function handleSendCode() {
    if (!hasBasicEmail) {
      setFormError('请输入格式正确的邮箱地址');
      return;
    }
    setFormError(null);
    try {
      const res = await sendOTP.mutateAsync({ url: sendCodeUrl, email: normalizedEmail });
      setCooldown(Math.max(res.cooldown_seconds, 1));
      setExpiresInSec(res.expires_in);
      toast.success('验证码已发送，请查收邮件');
      codeInputRef.current?.focus();
    } catch (err) {
      if (
        err instanceof APIError &&
        err.status === 429 &&
        err.rawMessage === 'otp cooldown active' &&
        err.retryAfter
      ) {
        const retryAfter = err.retryAfter;
        setCooldown((prev) => Math.max(prev, retryAfter));
      }
      setFormError(getErrorMessage(err));
    }
  }

  async function handleVerify(e: FormEvent) {
    e.preventDefault();
    const trimmedCode = code.trim();
    if (!hasBasicEmail) {
      setFormError('请输入格式正确的邮箱地址');
      return;
    }
    if (!/^\d{6}$/.test(trimmedCode)) {
      setFormError('请输入 6 位数字验证码');
      return;
    }
    setFormError(null);
    try {
      await verifyOTP.mutateAsync({
        url: verifyCodeUrl,
        email: normalizedEmail,
        code: trimmedCode,
      });
      void navigate(returnTo, { replace: true });
    } catch (err) {
      setFormError(getErrorMessage(err));
    }
  }

  const emailInputId = `email-otp-address-${id}`;
  const codeInputId = `email-otp-code-${id}`;

  return (
    <form className="space-y-3" onSubmit={handleVerify} noValidate>
      <div className="space-y-1.5">
        <Label htmlFor={emailInputId}>邮箱地址</Label>
        <Input
          id={emailInputId}
          name="email"
          type="email"
          autoComplete="email"
          placeholder="you@example.com"
          value={email}
          onChange={(e) => setEmail(e.target.value)}
        />
      </div>

      <div className="space-y-1.5">
        <div className="flex items-center justify-between gap-2">
          <Label htmlFor={codeInputId}>邮箱验证码</Label>
          {expiresInSec !== null && (
            <span className="text-[11px] font-medium text-ink-secondary">
              约 {Math.max(1, Math.round(expiresInSec / 60))} 分钟内有效
            </span>
          )}
        </div>
        <div className="flex gap-2">
          <Input
            ref={codeInputRef}
            id={codeInputId}
            name="emailOtpCode"
            type="text"
            inputMode="numeric"
            autoComplete="one-time-code"
            maxLength={6}
            placeholder="输入 6 位数字验证码"
            className="min-w-0 flex-1 font-mono tracking-widest placeholder:font-sans placeholder:tracking-normal"
            value={code}
            onChange={(e) => setCode(e.target.value.replace(/\D/g, '').slice(0, 6))}
          />
          <Button
            type="button"
            variant="outline"
            className="shrink-0"
            disabled={sendOTP.isPending || cooldown > 0 || !hasBasicEmail}
            onClick={() => void handleSendCode()}
          >
            {sendOTP.isPending ? '发送中…' : cooldown > 0 ? `${cooldown}s 后重试` : '获取验证码'}
          </Button>
        </div>
      </div>

      {formError && <ErrorAlert compact message={formError} />}

      <Button
        type="submit"
        variant="mint"
        className="w-full"
        disabled={verifyOTP.isPending || !hasBasicEmail || !/^\d{6}$/.test(code.trim())}
      >
        <Mail className="size-4" />
        {verifyOTP.isPending ? '正在验证…' : '使用邮箱登录'}
      </Button>
    </form>
  );
}
