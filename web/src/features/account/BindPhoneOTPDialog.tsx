import { type FormEvent, useEffect, useRef, useState } from 'react';
import { Smartphone } from 'lucide-react';
import { toast } from 'sonner';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Button } from '@/components/ui/button';
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog';
import { Input, Label } from '@/components/ui/input';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select';
import { useSendPhoneOTP } from '@/features/auth/api';
import { DIAL_CODES, normalizePhoneInput } from '@/features/auth/otp-helpers';
import { APIError } from '@/lib/api-client';
import { type FormError, formErrorFrom } from '@/lib/form-helpers';
import { useBindPhoneOTP } from './api';

interface BindPhoneOTPDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  sendCodeUrl: string;
  bindUrl: string;
}

export function BindPhoneOTPDialog({
  open,
  onOpenChange,
  sendCodeUrl,
  bindUrl,
}: BindPhoneOTPDialogProps) {
  const codeInputRef = useRef<HTMLInputElement>(null);
  const [dialCode, setDialCode] = useState('+86');
  const [phone, setPhone] = useState('');
  const [sentPhone, setSentPhone] = useState<string | null>(null);
  const [code, setCode] = useState('');
  const [cooldown, setCooldown] = useState(0);
  const [expiresInSec, setExpiresInSec] = useState<number | null>(null);
  const [formError, setFormError] = useState<FormError | null>(null);
  const [confirmDiscard, setConfirmDiscard] = useState(false);

  const sendOTP = useSendPhoneOTP();
  const bindOTP = useBindPhoneOTP();
  const busy = sendOTP.isPending || bindOTP.isPending;

  const coolingDown = cooldown > 0;
  useEffect(() => {
    if (!coolingDown) return;
    const timer = window.setInterval(() => {
      setCooldown((prev) => (prev <= 1 ? 0 : prev - 1));
    }, 1000);
    return () => window.clearInterval(timer);
  }, [coolingDown]);

  const normalizedPhone = normalizePhoneInput(dialCode, phone);
  const isSameSentPhone = sentPhone !== null && sentPhone === normalizedPhone;
  const targetCooldown = isSameSentPhone ? cooldown : 0;
  const hasDraft = phone.trim().length > 0 || code.trim().length > 0;

  function closeImmediately() {
    setPhone('');
    setSentPhone(null);
    setCode('');
    setCooldown(0);
    setExpiresInSec(null);
    setFormError(null);
    setConfirmDiscard(false);
    onOpenChange(false);
  }

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && busy) return;
    if (!nextOpen) {
      if (hasDraft) {
        setConfirmDiscard(true);
        return;
      }
      closeImmediately();
      return;
    }
    onOpenChange(true);
  }

  async function handleSendCode() {
    if (!normalizedPhone) {
      setFormError({ message: '请输入有效手机号' });
      return;
    }
    setFormError(null);
    try {
      const res = await sendOTP.mutateAsync({ url: sendCodeUrl, phone: normalizedPhone });
      setSentPhone(normalizedPhone);
      setCooldown(Math.max(res.cooldown_seconds, 1));
      setExpiresInSec(res.expires_in);
      toast.success('验证码已发送，请注意查收短信');
      codeInputRef.current?.focus();
    } catch (err) {
      if (err instanceof APIError && err.code === 'OTP_COOLDOWN' && err.retryAfter) {
        const retryAfter = err.retryAfter;
        setSentPhone(normalizedPhone);
        setCooldown((prev) => (isSameSentPhone ? Math.max(prev, retryAfter) : retryAfter));
      }
      setFormError(formErrorFrom(err));
    }
  }

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    const trimmedCode = code.trim();
    if (!normalizedPhone) {
      setFormError({ message: '请输入有效手机号' });
      return;
    }
    if (!/^\d{6}$/.test(trimmedCode)) {
      setFormError({ message: '请输入 6 位数字验证码' });
      return;
    }
    setFormError(null);
    try {
      const res = await bindOTP.mutateAsync({
        url: bindUrl,
        phone: normalizedPhone,
        code: trimmedCode,
      });
      toast.success(
        res.already_bound
          ? `手机号 ${res.identity.label} 此前已绑定到当前账号`
          : `已成功绑定手机号 ${res.identity.label}`,
      );
      closeImmediately();
    } catch (err) {
      setFormError(formErrorFrom(err));
    }
  }

  return (
    <>
      <Dialog open={open} onOpenChange={handleOpenChange}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>绑定手机验证码</DialogTitle>
            <DialogDescription>
              验证短信后将该手机号绑定到当前账号；若该手机号已绑定他人账号将拒绝合并。
            </DialogDescription>
          </DialogHeader>
          <form className="space-y-4" onSubmit={handleSubmit} noValidate>
            <div className="space-y-1.5">
              <Label htmlFor="bind-phone-number">手机号</Label>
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
                    id="bind-phone-dial"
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
                  id="bind-phone-number"
                  name="phone"
                  type="tel"
                  autoComplete="tel"
                  placeholder="13800138000"
                  className="min-w-0 flex-1"
                  autoFocus
                  value={phone}
                  onChange={(e) => {
                    setPhone(e.target.value);
                    setFormError(null);
                  }}
                />
              </div>
            </div>

            <div className="space-y-1.5">
              <div className="flex items-center justify-between gap-2">
                <Label htmlFor="bind-phone-code">短信验证码</Label>
                {expiresInSec !== null && (
                  <span className="text-xs font-medium text-ink-secondary">
                    约 {Math.max(1, Math.round(expiresInSec / 60))} 分钟内有效
                  </span>
                )}
              </div>
              <div className="flex gap-2">
                <Input
                  ref={codeInputRef}
                  id="bind-phone-code"
                  name="phoneBindCode"
                  type="text"
                  inputMode="numeric"
                  autoComplete="one-time-code"
                  maxLength={6}
                  placeholder="输入 6 位数字验证码"
                  className="min-w-0 flex-1 font-mono tracking-widest placeholder:font-sans placeholder:tracking-normal"
                  value={code}
                  onChange={(e) => {
                    setCode(e.target.value.replace(/\D/g, '').slice(0, 6));
                    setFormError(null);
                  }}
                />
                <Button
                  type="button"
                  variant="outline"
                  className="shrink-0 tabular-nums"
                  disabled={sendOTP.isPending || targetCooldown > 0 || !phone.trim()}
                  onClick={() => void handleSendCode()}
                >
                  {sendOTP.isPending
                    ? '发送中…'
                    : targetCooldown > 0
                      ? `${targetCooldown}s 后重试`
                      : '获取验证码'}
                </Button>
              </div>
            </div>

            {formError && (
              <ErrorAlert compact message={formError.message} error={formError.error} />
            )}

            <DialogFooter>
              <Button variant="outline" disabled={busy} onClick={() => handleOpenChange(false)}>
                取消
              </Button>
              <Button
                type="submit"
                variant="highlight"
                disabled={busy || !normalizedPhone || !/^\d{6}$/.test(code.trim())}
              >
                <Smartphone className="size-4" />
                {bindOTP.isPending ? '正在绑定…' : '确认绑定手机号'}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={confirmDiscard}
        onOpenChange={setConfirmDiscard}
        destructive={false}
        title="放弃绑定手机草稿？"
        description="手机号或验证码尚未提交，关闭后当前输入将会清空。"
        confirmLabel="确认放弃"
        cancelLabel="继续绑定"
        onConfirm={closeImmediately}
      />
    </>
  );
}
