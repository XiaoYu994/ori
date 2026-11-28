import { type FormEvent, useEffect, useRef, useState } from 'react';
import { Mail } from 'lucide-react';
import { toast } from 'sonner';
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
import { APIError, getErrorMessage } from '@/lib/api-client';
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
  const [code, setCode] = useState('');
  const [cooldown, setCooldown] = useState(0);
  const [expiresInSec, setExpiresInSec] = useState<number | null>(null);
  const [formError, setFormError] = useState<string | null>(null);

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

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && busy) return;
    if (!nextOpen) {
      setEmail('');
      setCode('');
      setCooldown(0);
      setExpiresInSec(null);
      setFormError(null);
    }
    onOpenChange(nextOpen);
  }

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

  async function handleSubmit(e: FormEvent) {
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
      handleOpenChange(false);
    } catch (err) {
      setFormError(getErrorMessage(err));
    }
  }

  return (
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
              onChange={(e) => setEmail(e.target.value)}
            />
          </div>

          <div className="space-y-1.5">
            <div className="flex items-center justify-between gap-2">
              <Label htmlFor="bind-email-code">邮箱验证码</Label>
              {expiresInSec !== null && (
                <span className="text-[11px] font-medium text-ink-secondary">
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
                onChange={(e) => setCode(e.target.value.replace(/\D/g, '').slice(0, 6))}
              />
              <Button
                type="button"
                variant="outline"
                className="shrink-0"
                disabled={sendOTP.isPending || cooldown > 0 || !hasBasicEmail}
                onClick={() => void handleSendCode()}
              >
                {sendOTP.isPending
                  ? '发送中…'
                  : cooldown > 0
                    ? `${cooldown}s 后重试`
                    : '获取验证码'}
              </Button>
            </div>
          </div>

          {formError && <ErrorAlert compact message={formError} />}

          <DialogFooter>
            <Button variant="outline" disabled={busy} onClick={() => handleOpenChange(false)}>
              取消
            </Button>
            <Button
              type="submit"
              variant="mint"
              disabled={busy || !hasBasicEmail || !/^\d{6}$/.test(code.trim())}
            >
              <Mail className="size-4" />
              {bindOTP.isPending ? '正在绑定…' : '确认绑定邮箱'}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
