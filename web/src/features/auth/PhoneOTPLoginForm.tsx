import { type FormEvent, useEffect, useRef, useState } from 'react';
import { ArrowRight, Send } from 'lucide-react';
import { useNavigate } from 'react-router';
import { toast } from 'sonner';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Button } from '@/components/ui/button';
import { Input, Label } from '@/components/ui/input';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select';
import { APIError, getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { useSendPhoneOTP, useVerifyPhoneOTP } from './api';
import { DIAL_CODES, normalizePhoneInput } from './otp-helpers';

interface PhoneOTPLoginFormProps {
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

export function PhoneOTPLoginForm({
  id,
  sendCodeUrl,
  verifyCodeUrl,
  returnTo,
  inviteToken,
}: PhoneOTPLoginFormProps) {
  const navigate = useNavigate();
  const codeInputRef = useRef<HTMLInputElement>(null);
  const errorNonceRef = useRef(0);
  const [step, setStep] = useState<'input' | 'verify'>('input');
  const [stepAnim, setStepAnim] = useState<'none' | 'forward' | 'back'>('none');
  const [dialCode, setDialCode] = useState('+86');
  const [phone, setPhone] = useState('');
  const [sentPhone, setSentPhone] = useState<string | null>(null);
  const [code, setCode] = useState('');
  const [cooldown, setCooldown] = useState(0);
  const [expiresInSec, setExpiresInSec] = useState<number | null>(null);
  const [formError, setFormError] = useState<FormErrorState | null>(null);

  const sendOTP = useSendPhoneOTP();
  const verifyOTP = useVerifyPhoneOTP();

  const coolingDown = cooldown > 0;
  useEffect(() => {
    if (!coolingDown) return;
    const timer = window.setInterval(() => {
      setCooldown((prev) => (prev <= 1 ? 0 : prev - 1));
    }, 1000);
    return () => window.clearInterval(timer);
  }, [coolingDown]);

  const normalizedPhone = normalizePhoneInput(dialCode, phone);
  // 冷却倒计时仅绑定已发码的同一手机号；用户点「更换」改填新号后立即放开重新发送。
  const isSameSentPhone = sentPhone !== null && sentPhone === normalizedPhone;
  const targetCooldown = isSameSentPhone ? cooldown : 0;

  function showError(message: string, error?: unknown) {
    errorNonceRef.current += 1;
    setFormError({ message, error, nonce: errorNonceRef.current });
  }

  async function requestCode() {
    if (!normalizedPhone) {
      showError('请输入有效手机号');
      return;
    }
    setFormError(null);
    try {
      const res = await sendOTP.mutateAsync({
        url: sendCodeUrl,
        phone: normalizedPhone,
        inviteToken,
      });
      setSentPhone(normalizedPhone);
      setCooldown(Math.max(res.cooldown_seconds, 1));
      setExpiresInSec(res.expires_in);
      toast.success('验证码已发送，请注意查收短信');
      if (step === 'input') {
        setStepAnim('forward');
        setStep('verify');
      } else {
        codeInputRef.current?.focus();
      }
    } catch (err) {
      if (err instanceof APIError && err.code === 'OTP_COOLDOWN' && err.retryAfter) {
        const retryAfter = err.retryAfter;
        setSentPhone(normalizedPhone);
        setCooldown((prev) => (isSameSentPhone ? Math.max(prev, retryAfter) : retryAfter));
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
    if (!normalizedPhone) {
      showError('请输入有效手机号');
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
        phone: normalizedPhone,
        code: trimmedCode,
        inviteToken,
      });
      void navigate(returnTo, { replace: true });
    } catch (err) {
      showError(getErrorMessage(err), err);
    }
  }

  const phoneInputId = `phone-otp-number-${id}`;
  const codeInputId = `phone-otp-code-${id}`;

  if (step === 'verify') {
    return (
      <form
        className={cn('space-y-3.5', stepAnim === 'forward' && 'ori-step-forward')}
        onSubmit={handleVerify}
        noValidate
      >
        <div className="flex items-center justify-between gap-2 rounded-lg border border-border-soft bg-paper-warm/75 px-3 py-2 text-xs">
          <span className="min-w-0 truncate text-ink-secondary" title={normalizedPhone}>
            已发至 <strong className="font-mono font-semibold text-ink">{normalizedPhone}</strong>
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
            <Label htmlFor={codeInputId}>短信验证码</Label>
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
            name="otpCode"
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
          disabled={verifyOTP.isPending || !normalizedPhone || !/^\d{6}$/.test(code.trim())}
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
        <Label htmlFor={phoneInputId}>手机号</Label>
        <div className="flex gap-2">
          <Select
            name="dialCode"
            value={dialCode}
            onValueChange={(next) => {
              setDialCode(next);
              setFormError(null);
            }}
          >
            <SelectTrigger
              id={`phone-otp-dial-${id}`}
              aria-label="国家区号"
              className="h-10 w-[82px] shrink-0 px-2.5 font-mono text-xs"
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {DIAL_CODES.map((dc) => (
                <SelectItem key={dc.value} value={dc.value} className="font-mono text-xs">
                  {dc.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Input
            autoFocus={stepAnim === 'back'}
            id={phoneInputId}
            name="phone"
            type="tel"
            autoComplete="tel"
            placeholder="13800138000"
            className="h-10 min-w-0 flex-1"
            value={phone}
            onChange={(e) => {
              setPhone(e.target.value);
              setFormError(null);
            }}
          />
        </div>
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
          disabled={sendOTP.isPending || targetCooldown > 0 || !phone.trim()}
        >
          {sendOTP.isPending
            ? '发送中…'
            : targetCooldown > 0
              ? `${targetCooldown}s 后重试`
              : '获取验证码'}
          <Send className="size-4 transition-transform duration-150 group-hover:translate-x-0.5 group-hover:-translate-y-0.5" />
        </Button>

        {isSameSentPhone && Boolean(normalizedPhone) && (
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
