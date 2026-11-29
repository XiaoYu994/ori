import { type FormEvent, useEffect, useRef, useState } from 'react';
import { Smartphone } from 'lucide-react';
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
import { useSendPhoneOTP, useVerifyPhoneOTP } from './api';
import { DIAL_CODES, normalizePhoneInput } from './otp-helpers';

interface PhoneOTPLoginFormProps {
  id: string;
  sendCodeUrl: string;
  verifyCodeUrl: string;
  returnTo: string;
}

export function PhoneOTPLoginForm({
  id,
  sendCodeUrl,
  verifyCodeUrl,
  returnTo,
}: PhoneOTPLoginFormProps) {
  const navigate = useNavigate();
  const codeInputRef = useRef<HTMLInputElement>(null);
  const [dialCode, setDialCode] = useState('+86');
  const [phone, setPhone] = useState('');
  const [code, setCode] = useState('');
  const [cooldown, setCooldown] = useState(0);
  const [expiresInSec, setExpiresInSec] = useState<number | null>(null);
  const [formError, setFormError] = useState<string | null>(null);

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

  async function handleSendCode() {
    if (!normalizedPhone) {
      setFormError('请输入有效手机号');
      return;
    }
    setFormError(null);
    try {
      const res = await sendOTP.mutateAsync({ url: sendCodeUrl, phone: normalizedPhone });
      setCooldown(Math.max(res.cooldown_seconds, 1));
      setExpiresInSec(res.expires_in);
      toast.success('验证码已发送，请注意查收短信');
      codeInputRef.current?.focus();
    } catch (err) {
      if (err instanceof APIError && err.code === 'OTP_COOLDOWN' && err.retryAfter) {
        const retryAfter = err.retryAfter;
        setCooldown((prev) => Math.max(prev, retryAfter));
      }
      setFormError(getErrorMessage(err));
    }
  }

  async function handleVerify(e: FormEvent) {
    e.preventDefault();
    const trimmedCode = code.trim();
    if (!normalizedPhone) {
      setFormError('请输入有效手机号');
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
        phone: normalizedPhone,
        code: trimmedCode,
      });
      void navigate(returnTo, { replace: true });
    } catch (err) {
      setFormError(getErrorMessage(err));
    }
  }

  const phoneInputId = `phone-otp-number-${id}`;
  const codeInputId = `phone-otp-code-${id}`;

  return (
    <form className="space-y-3" onSubmit={handleVerify} noValidate>
      <div className="space-y-1.5">
        <Label htmlFor={phoneInputId}>手机号</Label>
        <div className="flex gap-2">
          <Select name="dialCode" value={dialCode} onValueChange={setDialCode}>
            <SelectTrigger
              id={`phone-otp-dial-${id}`}
              aria-label="国家区号"
              className="w-[82px] shrink-0 px-2.5 font-mono text-xs"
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
            id={phoneInputId}
            name="phone"
            type="tel"
            autoComplete="tel"
            placeholder="13800138000"
            className="min-w-0 flex-1"
            value={phone}
            onChange={(e) => setPhone(e.target.value)}
          />
        </div>
      </div>

      <div className="space-y-1.5">
        <div className="flex items-center justify-between gap-2">
          <Label htmlFor={codeInputId}>短信验证码</Label>
          {expiresInSec !== null && (
            <span className="text-xs font-medium text-ink-secondary">
              约 {Math.max(1, Math.round(expiresInSec / 60))} 分钟内有效
            </span>
          )}
        </div>
        <div className="flex gap-2">
          <Input
            ref={codeInputRef}
            id={codeInputId}
            name="otpCode"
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
            disabled={sendOTP.isPending || cooldown > 0 || !normalizedPhone}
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
        disabled={verifyOTP.isPending || !normalizedPhone || !/^\d{6}$/.test(code.trim())}
      >
        <Smartphone className="size-4" />
        {verifyOTP.isPending ? '正在验证…' : '使用手机号登录'}
      </Button>
    </form>
  );
}
