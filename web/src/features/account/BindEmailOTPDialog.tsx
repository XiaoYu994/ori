import { type FormEvent, useEffect, useRef, useState } from 'react';
import { Mail } from 'lucide-react';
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
import { useSendEmailOTP } from '@/features/auth/api';
import { isBasicEmail, normalizeEmailDraft } from '@/features/auth/otp-helpers';
import { APIError } from '@/lib/api-client';
import { type FormError, formErrorFrom } from '@/lib/form-helpers';
import { useBindEmailOTP } from './api';

interface BindEmailOTPDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  sendCodeUrl: string;
  bindUrl: string;
}

export function BindEmailOTPDialog({
  open,
  onOpenChange,
  sendCodeUrl,
  bindUrl,
}: BindEmailOTPDialogProps) {
  const codeInputRef = useRef<HTMLInputElement>(null);
  const [email, setEmail] = useState('');
  const [sentEmail, setSentEmail] = useState<string | null>(null);
  const [code, setCode] = useState('');
  const [cooldown, setCooldown] = useState(0);
  const [expiresInSec, setExpiresInSec] = useState<number | null>(null);
  const [formError, setFormError] = useState<FormError | null>(null);
  const [confirmDiscard, setConfirmDiscard] = useState(false);

  const sendOTP = useSendEmailOTP();
  const bindOTP = useBindEmailOTP();
  const busy = sendOTP.isPending || bindOTP.isPending;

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
  const isSameSentEmail = sentEmail !== null && sentEmail === normalizedEmail;
  const targetCooldown = isSameSentEmail ? cooldown : 0;
  const hasDraft = email.trim().length > 0 || code.trim().length > 0;

  function closeImmediately() {
    setEmail('');
    setSentEmail(null);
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
    if (!hasBasicEmail) {
      setFormError({ message: '请输入格式正确的邮箱地址' });
      return;
    }
    setFormError(null);
    try {
      const res = await sendOTP.mutateAsync({ url: sendCodeUrl, email: normalizedEmail });
      setSentEmail(normalizedEmail);
      setCooldown(Math.max(res.cooldown_seconds, 1));
      setExpiresInSec(res.expires_in);
      toast.success('验证码已发送，请查收邮件');
      codeInputRef.current?.focus();
    } catch (err) {
      if (err instanceof APIError && err.code === 'OTP_COOLDOWN' && err.retryAfter) {
        const retryAfter = err.retryAfter;
        setSentEmail(normalizedEmail);
        setCooldown((prev) => (isSameSentEmail ? Math.max(prev, retryAfter) : retryAfter));
      }
      setFormError(formErrorFrom(err));
    }
  }

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    const trimmedCode = code.trim();
    if (!hasBasicEmail) {
      setFormError({ message: '请输入格式正确的邮箱地址' });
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
        email: normalizedEmail,
        code: trimmedCode,
      });
      toast.success(
        res.already_bound
          ? `邮箱「${res.identity.label}」此前已绑定到当前账号`
          : `已成功绑定邮箱「${res.identity.label}」`,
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
            <DialogTitle>绑定邮箱验证码</DialogTitle>
            <DialogDescription>
              验证邮箱所有权后将其绑定为当前账号的备用登录方式；若该邮箱已属于他人账号将拒绝合并。
            </DialogDescription>
          </DialogHeader>
          <form className="space-y-4" onSubmit={handleSubmit} noValidate>
            <div className="space-y-1.5">
              <Label htmlFor="bind-email-address">邮箱地址</Label>
              <Input
                id="bind-email-address"
                name="email"
                type="email"
                autoComplete="email"
                placeholder="you@example.com"
                autoFocus
                value={email}
                onChange={(e) => {
                  setEmail(e.target.value);
                  setFormError(null);
                }}
              />
            </div>

            <div className="space-y-1.5">
              <div className="flex items-center justify-between gap-2">
                <Label htmlFor="bind-email-code">邮箱验证码</Label>
                {expiresInSec !== null && (
                  <span className="text-xs font-medium text-ink-secondary">
                    约 {Math.max(1, Math.round(expiresInSec / 60))} 分钟内有效
                  </span>
                )}
              </div>
              <div className="flex gap-2">
                <Input
                  ref={codeInputRef}
                  id="bind-email-code"
                  name="emailBindCode"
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
                  disabled={sendOTP.isPending || targetCooldown > 0 || !email.trim()}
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
                disabled={busy || !hasBasicEmail || !/^\d{6}$/.test(code.trim())}
              >
                <Mail className="size-4" />
                {bindOTP.isPending ? '正在绑定…' : '确认绑定邮箱'}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={confirmDiscard}
        onOpenChange={setConfirmDiscard}
        destructive={false}
        title="放弃绑定邮箱草稿？"
        description="邮箱或验证码尚未提交，关闭后当前输入将会清空。"
        confirmLabel="确认放弃"
        cancelLabel="继续绑定"
        onConfirm={closeImmediately}
      />
    </>
  );
}
