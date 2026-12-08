import { type ReactNode, useState } from 'react';
import { CheckCircle2, Eye, EyeOff, ShieldAlert } from 'lucide-react';
import { ConfirmDialog } from './ConfirmDialog';
import { CopyButton } from './CopyButton';
import { Button } from './ui/button';
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from './ui/dialog';

function maskSecret(secret: string): string {
  if (secret.length <= 12) return '•'.repeat(secret.length);
  return `${secret.slice(0, 8)}${'•'.repeat(14)}${secret.slice(-4)}`;
}

export interface OneTimeSecretViewProps {
  title: string;
  description: ReactNode;
  secret: string;
  secretTestId?: string;
  copyLabel?: string;
  copyToastMessage?: string;
  copied: boolean;
  onCopied: () => void;
  onRequestClose: () => void;
  secondaryAction?: {
    label: string;
    onClick: () => void;
  };
  children?: ReactNode;
}

/*
  一次性明文密钥弹窗视图：
  默认掩码防投屏泄露，点击复制无需展露明文；配合调用方使用 secret 作为 key 挂载，
  确保连续签发或轮换密钥时自动重置明文遮罩态。
*/
export function OneTimeSecretView({
  title,
  description,
  secret,
  secretTestId,
  copyLabel = '复制密钥',
  copyToastMessage = '已复制明文密钥',
  copied,
  onCopied,
  onRequestClose,
  secondaryAction,
  children,
}: OneTimeSecretViewProps) {
  const [revealed, setRevealed] = useState(false);

  return (
    <>
      <DialogHeader>
        <div className="flex items-start gap-3">
          <span className="mt-0.5 flex size-9 shrink-0 items-center justify-center rounded-xl border-[1.25px] border-ink bg-hl-yellow text-ink">
            <ShieldAlert className="size-4" />
          </span>
          <div className="min-w-0 space-y-1">
            <DialogTitle>{title}</DialogTitle>
            <DialogDescription>{description}</DialogDescription>
          </div>
        </div>
      </DialogHeader>

      <div className="space-y-4">
        <div className="space-y-2.5 rounded-xl border-[1.25px] border-ink bg-[#FFFBEB] p-3">
          <div className="flex flex-col gap-2 sm:flex-row sm:items-center">
            <code
              data-testid={secretTestId}
              className="min-w-0 flex-1 break-all rounded-lg border-[1.25px] border-ink/80 bg-card px-3 py-2 font-mono text-xs text-ink"
            >
              {revealed ? secret : maskSecret(secret)}
            </code>
            <div className="flex shrink-0 items-center gap-1.5">
              <Button
                variant="outline"
                size="sm"
                aria-label={revealed ? '隐藏明文密钥' : '显示明文密钥'}
                onClick={() => setRevealed((prev) => !prev)}
              >
                {revealed ? <EyeOff className="size-3.5" /> : <Eye className="size-3.5" />}
                {revealed ? '隐藏' : '显示明文'}
              </Button>
              <CopyButton
                value={secret}
                variant="pill"
                size="sm"
                label={copyLabel}
                toastMessage={copyToastMessage}
                fallbackMessage="剪贴板不可用，请点击「显示明文」后手动复制"
                onCopied={onCopied}
              />
            </div>
          </div>

          {copied ? (
            <p className="inline-flex items-center gap-1.5 text-xs font-medium text-emerald-800">
              <CheckCircle2 className="size-3.5 shrink-0" />
              已复制到剪贴板，关闭后将无法再次查看此明文。
            </p>
          ) : (
            <p className="text-xs text-ink-secondary">
              密钥明文仅在此处展示一次，请先复制并妥善保存。
            </p>
          )}
        </div>

        {children}
      </div>

      <DialogFooter>
        {secondaryAction && (
          <Button type="button" variant="outline" onClick={secondaryAction.onClick}>
            {secondaryAction.label}
          </Button>
        )}
        <Button type="button" variant="highlight" onClick={onRequestClose}>
          {copied ? '完成' : '我已保存，关闭'}
        </Button>
      </DialogFooter>
    </>
  );
}

interface OneTimeSecretLeaveConfirmProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title?: string;
  description?: string;
  confirmLabel?: string;
  onConfirm: () => void;
}

export function OneTimeSecretLeaveConfirm({
  open,
  onOpenChange,
  title = '尚未复制明文密钥，确认离开？',
  description = '该密钥仅在此处完整展示一次，关闭后将无法再次查看；若遗失需重新签发或更换。',
  confirmLabel = '确认关闭',
  onConfirm,
}: OneTimeSecretLeaveConfirmProps) {
  return (
    <ConfirmDialog
      open={open}
      onOpenChange={onOpenChange}
      title={title}
      description={description}
      confirmLabel={confirmLabel}
      cancelLabel="返回复制"
      onConfirm={onConfirm}
    />
  );
}

interface OneTimeSecretDialogProps {
  open: boolean;
  title: string;
  description: ReactNode;
  secret: string;
  secretTestId?: string;
  copyLabel?: string;
  copyToastMessage?: string;
  contentClassName?: string;
  onClose: () => void;
  children?: ReactNode;
}

/*
  独立一次性密钥展示弹窗：
  用于密钥轮换等无需前置表单的场景；屏蔽遮罩误点击，未复制前尝试关闭或按 Esc 时先二次确认。
*/
export function OneTimeSecretDialog({
  open,
  title,
  description,
  secret,
  secretTestId,
  copyLabel,
  copyToastMessage,
  contentClassName,
  onClose,
  children,
}: OneTimeSecretDialogProps) {
  const [copied, setCopied] = useState(false);
  const [confirmClose, setConfirmClose] = useState(false);

  function handleRequestClose() {
    if (!copied) {
      setConfirmClose(true);
      return;
    }
    onClose();
  }

  return (
    <>
      <Dialog
        open={open}
        onOpenChange={(nextOpen) => {
          if (!nextOpen) handleRequestClose();
        }}
      >
        <DialogContent className={contentClassName} onInteractOutside={(e) => e.preventDefault()}>
          <OneTimeSecretView
            key={secret}
            title={title}
            description={description}
            secret={secret}
            secretTestId={secretTestId}
            copyLabel={copyLabel}
            copyToastMessage={copyToastMessage}
            copied={copied}
            onCopied={() => setCopied(true)}
            onRequestClose={handleRequestClose}
          >
            {children}
          </OneTimeSecretView>
        </DialogContent>
      </Dialog>

      <OneTimeSecretLeaveConfirm
        open={confirmClose}
        onOpenChange={setConfirmClose}
        onConfirm={() => {
          setConfirmClose(false);
          onClose();
        }}
      />
    </>
  );
}
