import { type FormEvent, useEffect, useRef, useState } from 'react';
import { ArrowRight, Send } from 'lucide-react';
import { useNavigate } from 'react-router';
import { toast } from 'sonner';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Button } from '@/components/ui/button';
import { Input, Label } from '@/components/ui/input';
import { APIError, getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { useSendEmailOTP, useVerifyEmailOTP } from './api';
import { isBasicEmail, normalizeEmailDraft } from './otp-helpers';

interface EmailOTPLoginFormProps {
  id: string;
  sendCodeUrl: string;
  verifyCodeUrl: string;
  returnTo: string;
  inviteToken?: string;
}

interface FormErrorState {
  message: string;
  error?: unknown;
  nonce: number;
}

export function EmailOTPLoginForm({
  id,
  sendCodeUrl,
  verifyCodeUrl,
  returnTo,
  inviteToken,
}: EmailOTPLoginFormProps) {
  const navigate = useNavigate();
  const codeInputRef = useRef<HTMLInputElement>(null);
  const errorNonceRef = useRef(0);
  const [step, setStep] = useState<'input' | 'verify'>('input');
  const [stepAnim, setStepAnim] = useState<'none' | 'forward' | 'back'>('none');
  const [email, setEmail] = useState('');
  const [sentEmail, setSentEmail] = useState<string | null>(null);
  const [code, setCode] = useState('');
  const [cooldown, setCooldown] = useState(0);
  const [expiresInSec, setExpiresInSec] = useState<number | null>(null);
  const [formError, setFormError] = useState<FormErrorState | null>(null);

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
  // 冷却倒计时仅绑定已发码的同一邮箱；用户点「更换」改填新邮箱后立即放开重新发送。
  const isSameSentEmail = sentEmail !== null && sentEmail === normalizedEmail;
  const targetCooldown = isSameSentEmail ? cooldown : 0;

  function showError(message: string, error?: unknown) {
    errorNonceRef.current += 1;
    setFormError({ message, error, nonce: errorNonceRef.current });
  }

  async function requestCode() {
    if (!hasBasicEmail) {
      showError('请输入格式正确的邮箱地址');
      return;
    }
    setFormError(null);
    try {
      const res = await sendOTP.mutateAsync({
        url: sendCodeUrl,
        email: normalizedEmail,
        inviteToken,
      });
      setSentEmail(normalizedEmail);
      setCooldown(Math.max(res.cooldown_seconds, 1));
      setExpiresInSec(res.expires_in);
      toast.success('验证码已发送，请查收邮件');
      if (step === 'input') {
        setStepAnim('forward');
        setStep('verify');
      } else {
        codeInputRef.current?.focus();
      }
    } catch (err) {
      if (err instanceof APIError && err.code === 'OTP_COOLDOWN' && err.retryAfter) {
        const retryAfter = err.retryAfter;
        setSentEmail(normalizedEmail);
        setCooldown((prev) => (isSameSentEmail ? Math.max(prev, retryAfter) : retryAfter));
      }
      showError(getErrorMessage(err), err);
    }
  }

  function handleStep1Submit(e: FormEvent) {
    e.preventDefault();
    void requestCode();
  }

  function handleBackToInput() {
    setFormError(null);
    setCode('');
    setStepAnim('back');
    setStep('input');
  }

  function handleEnterExistingCode() {
    setFormError(null);
    setStepAnim('forward');
    setStep('verify');
  }

  async function handleVerify(e: FormEvent) {
    e.preventDefault();
    const trimmedCode = code.trim();
    if (!hasBasicEmail) {
      showError('请输入格式正确的邮箱地址');
      return;
    }
    if (!/^\d{6}$/.test(trimmedCode)) {
      showError('请输入 6 位数字验证码');
      return;
    }
    setFormError(null);
    try {
      await verifyOTP.mutateAsync({
        url: verifyCodeUrl,
        email: normalizedEmail,
        code: trimmedCode,
        inviteToken,
      });
      void navigate(returnTo, { replace: true });
    } catch (err) {
      showError(getErrorMessage(err), err);
    }
  }

  const emailInputId = `email-otp-address-${id}`;
  const codeInputId = `email-otp-code-${id}`;

  if (step === 'verify') {
    return (
      <form
        className={cn('space-y-3.5', stepAnim === 'forward' && 'ori-step-forward')}
        onSubmit={handleVerify}
        noValidate
      >
        <div className="flex items-center justify-between gap-2 rounded-lg border border-border-soft bg-paper-warm/75 px-3 py-2 text-xs">
          <span className="min-w-0 truncate text-ink-secondary" title={normalizedEmail}>
            已发至 <strong className="font-mono font-semibold text-ink">{normalizedEmail}</strong>
          </span>
          <button
            type="button"
            onClick={handleBackToInput}
            className="shrink-0 cursor-pointer font-medium text-ink underline decoration-hl-yellow decoration-[3px] underline-offset-2 hover:decoration-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink"
          >
            更换
          </button>
        </div>

        <div className="space-y-1.5">
          <div className="flex items-center justify-between gap-2">
            <Label htmlFor={codeInputId}>邮箱验证码</Label>
            <button
              type="button"
              disabled={sendOTP.isPending || cooldown > 0}
              onClick={() => void requestCode()}
              className="cursor-pointer text-xs font-medium tabular-nums text-ink underline decoration-hl-yellow decoration-[3px] underline-offset-2 hover:decoration-ink disabled:cursor-not-allowed disabled:text-muted-foreground disabled:no-underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink"
            >
              {sendOTP.isPending ? '发送中…' : cooldown > 0 ? `${cooldown}s 后重试` : '重新发送'}
            </button>
          </div>
          <Input
            ref={codeInputRef}
            autoFocus
            id={codeInputId}
            name="emailOtpCode"
            type="text"
            inputMode="numeric"
            autoComplete="one-time-code"
            maxLength={6}
            placeholder="输入 6 位数字验证码"
            className="h-10 text-center font-mono text-base font-semibold tracking-[0.35em] placeholder:font-sans placeholder:text-sm placeholder:font-normal placeholder:tracking-normal"
            value={code}
            onChange={(e) => {
              setCode(e.target.value.replace(/\D/g, '').slice(0, 6));
              setFormError(null);
            }}
          />
          {expiresInSec !== null && (
            <p className="text-xs tabular-nums text-muted-foreground">
              约 {Math.max(1, Math.round(expiresInSec / 60))} 分钟内有效
            </p>
          )}
        </div>

        {formError && (
          <ErrorAlert
            key={formError.nonce}
            compact
            message={formError.message}
            error={formError.error}
            className="ori-shake"
          />
        )}

        <Button
          type="submit"
          variant="highlight"
          size="lg"
          className="group w-full font-semibold"
          disabled={verifyOTP.isPending || !hasBasicEmail || !/^\d{6}$/.test(code.trim())}
        >
          {verifyOTP.isPending ? '正在验证…' : '验证并登录'}
          <ArrowRight className="size-4 transition-transform duration-150 group-hover:translate-x-0.5" />
        </Button>
      </form>
    );
  }

  return (
    <form
      className={cn('space-y-3.5', stepAnim === 'back' && 'ori-step-back')}
      onSubmit={handleStep1Submit}
      noValidate
    >
      <div className="space-y-1.5">
        <Label htmlFor={emailInputId}>邮箱地址</Label>
        <Input
          autoFocus={stepAnim === 'back'}
          id={emailInputId}
          name="email"
          type="email"
          autoComplete="email"
          placeholder="you@example.com"
          className="h-10"
          value={email}
          onChange={(e) => {
            setEmail(e.target.value);
            setFormError(null);
          }}
        />
      </div>

      {formError && (
        <ErrorAlert
          key={formError.nonce}
          compact
          message={formError.message}
          error={formError.error}
          className="ori-shake"
        />
      )}

      <div className="space-y-2">
        <Button
          type="submit"
          variant="highlight"
          size="lg"
          className="group w-full font-semibold tabular-nums"
          disabled={sendOTP.isPending || targetCooldown > 0 || !email.trim()}
        >
          {sendOTP.isPending
            ? '发送中…'
            : targetCooldown > 0
              ? `${targetCooldown}s 后重试`
              : '获取验证码'}
          <Send className="size-4 transition-transform duration-150 group-hover:translate-x-0.5 group-hover:-translate-y-0.5" />
        </Button>

        {isSameSentEmail && hasBasicEmail && (
          <div className="text-center">
            <button
              type="button"
              onClick={handleEnterExistingCode}
              className="cursor-pointer text-xs font-medium text-ink-secondary underline decoration-hl-yellow decoration-[3px] underline-offset-4 hover:text-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink"
            >
              已有验证码？直接填写
            </button>
          </div>
        )}
      </div>
    </form>
  );
}
