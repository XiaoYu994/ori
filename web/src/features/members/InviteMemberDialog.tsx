import { useState } from 'react';
import { zodResolver } from '@hookform/resolvers/zod';
import { Link2, Mail } from 'lucide-react';
import { useForm } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { routes } from '@/app/routes';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { CopyButton } from '@/components/CopyButton';
import { CourierCat } from '@/components/CourierCat';
import { ErrorAlert } from '@/components/ErrorAlert';
import {
  createInitialExpiration,
  type ExpirationSelection,
  resolveExpiration,
} from '@/components/expiration-helpers';
import { ExpirationPicker } from '@/components/ExpirationPicker';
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
import { type Role, useEmailEnabled } from '@/features/auth/api';
import { assignableRolesFor, ROLE_LABELS } from '@/features/auth/permissions';
import { APIError } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { applyServerFieldError, type FormError } from '@/lib/form-helpers';
import { type CreatedInvitation, useCreateInvitation } from './api';

type InviteMode = 'email' | 'link';

const ROLE_DESCRIPTIONS: Record<Role, string> = {
  owner: '完全控制组织、成员、API\u00A0Key、Webhook 与审计日志',
  admin: '管理成员（除所有者）、短链、API\u00A0Key、Webhook 与审计日志',
  member: '创建、编辑、停用与删除短链，查看点击统计',
  viewer: '仅可浏览短链列表、访问统计与成员名单',
};

const inviteMemberSchema = z
  .object({
    mode: z.enum(['email', 'link']),
    email: z.string(),
    role: z.enum(['owner', 'admin', 'member', 'viewer']),
  })
  .superRefine((val, ctx) => {
    if (val.mode === 'email') {
      const trimmed = val.email.trim();
      if (!trimmed) {
        ctx.addIssue({ code: 'custom', path: ['email'], message: '请输入受邀邮箱' });
        return;
      }
      if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(trimmed)) {
        ctx.addIssue({ code: 'custom', path: ['email'], message: '请输入格式正确的邮箱地址' });
      }
    }
  });

type InviteMemberFormValues = z.infer<typeof inviteMemberSchema>;

interface InviteMemberDialogProps {
  orgId: number;
  actorRole: Role;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onClosedAfterInvite?: () => void;
}

export function InviteMemberDialog({
  orgId,
  actorRole,
  open,
  onOpenChange,
  onClosedAfterInvite,
}: InviteMemberDialogProps) {
  const [expiration, setExpiration] = useState<ExpirationSelection>(() =>
    createInitialExpiration('create'),
  );
  const [expiresAtError, setExpiresAtError] = useState<string | null>(null);
  const [formError, setFormError] = useState<FormError | null>(null);
  const [createdInv, setCreatedInv] = useState<CreatedInvitation | null>(null);
  const [hasCreatedInSession, setHasCreatedInSession] = useState(false);
  const [inviteCopied, setInviteCopied] = useState(false);
  const [pendingInviteAction, setPendingInviteAction] = useState<'close' | 'another' | null>(null);
  const [confirmDiscard, setConfirmDiscard] = useState(false);

  const emailEnabled = useEmailEnabled(open);
  const createInvitation = useCreateInvitation(orgId);
  const roles = assignableRolesFor(actorRole);

  const {
    register,
    watch,
    setValue,
    setError,
    clearErrors,
    reset,
    handleSubmit,
    formState: { errors, isDirty },
  } = useForm<InviteMemberFormValues>({
    resolver: zodResolver(inviteMemberSchema),
    defaultValues: { mode: 'email', email: '', role: 'member' },
  });

  const mode = watch('mode');
  const role = watch('role');
  const expirationDirty = expiration.kind !== 'never';
  const requiresManualLinkCopy = Boolean(createdInv && (!createdInv.email || !emailEnabled));

  function resetDraft() {
    reset({ mode: 'email', email: '', role: 'member' });
    setExpiration(createInitialExpiration('create'));
    setExpiresAtError(null);
    setFormError(null);
    setCreatedInv(null);
    setInviteCopied(false);
    setPendingInviteAction(null);
    setConfirmDiscard(false);
  }

  function closeDialog() {
    const shouldNotify = hasCreatedInSession;
    resetDraft();
    setHasCreatedInSession(false);
    onOpenChange(false);
    if (shouldNotify) {
      onClosedAfterInvite?.();
    }
  }

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && createInvitation.isPending) return;
    if (!nextOpen) {
      if (requiresManualLinkCopy && !inviteCopied) {
        setPendingInviteAction('close');
        return;
      }
      if (!createdInv && (isDirty || expirationDirty)) {
        setConfirmDiscard(true);
        return;
      }
      closeDialog();
      return;
    }
    onOpenChange(true);
  }

  function handleModeChange(nextMode: InviteMode) {
    setValue('mode', nextMode, { shouldDirty: false });
    clearErrors('email');
    setFormError(null);
  }

  async function onValidSubmit(values: InviteMemberFormValues) {
    const exp = resolveExpiration(expiration);
    if (exp.action === 'error') {
      setExpiresAtError(exp.message);
      return;
    }
    setExpiresAtError(null);
    setFormError(null);
    const trimmed = values.email.trim();
    try {
      const created = await createInvitation.mutateAsync({
        ...(values.mode === 'email' ? { email: trimmed } : {}),
        role: values.role,
        ...(exp.action === 'set' ? { expires_at: exp.iso } : {}),
      });
      toast.success(
        created.email ? `已登记对 ${created.email} 的邀请` : '已生成一次性直兑邀请链接',
      );
      setCreatedInv(created);
      setHasCreatedInSession(true);
    } catch (err) {
      if (err instanceof APIError && err.field === 'expires_at') {
        setExpiresAtError(err.message);
        return;
      }
      setFormError(applyServerFieldError(err, setError, ['email', 'role']));
    }
  }

  const inviteUrl = createdInv
    ? `${window.location.origin}${routes.invitationAccept(createdInv.invite_token)}`
    : '';

  return (
    <>
      <Dialog open={open} onOpenChange={handleOpenChange}>
        <DialogContent>
          {createdInv ? (
            <>
              <DialogHeader>
                <div className="flex items-center gap-3">
                  <CourierCat pose="success" className="size-14 shrink-0" />
                  <div className="space-y-1">
                    <DialogTitle>邀请已登记</DialogTitle>
                    <DialogDescription>
                      {createdInv.email ? (
                        emailEnabled ? (
                          <>
                            系统将自动向{' '}
                            <strong className="font-mono text-ink">{createdInv.email}</strong>{' '}
                            发送包含直兑链接的邀请邮件；对方也可使用该已验证邮箱直接登录以{' '}
                            {ROLE_LABELS[createdInv.role]} 身份加入组织。
                          </>
                        ) : (
                          <>
                            当前未开启自动邀请邮件，请复制下方专属直兑链接发送给{' '}
                            <strong className="font-mono text-ink">{createdInv.email}</strong>
                            ；对方使用该已验证邮箱登录后也可自动以 {
                              ROLE_LABELS[createdInv.role]
                            }{' '}
                            身份加入组织。
                          </>
                        )
                      ) : (
                        <>
                          已生成不限邮箱的一次性邀请链接（角色：
                          <strong className="text-ink">{ROLE_LABELS[createdInv.role]}</strong>
                          ），支持单点登录、GitHub 与手机号验证码等任意登录方式直接接受加入。
                        </>
                      )}
                    </DialogDescription>
                  </div>
                </div>
              </DialogHeader>

              <div className="space-y-2">
                <div className="flex items-start gap-2 rounded-xl border-[1.25px] border-ink bg-paper-warm/60 px-3 py-2.5">
                  <code className="min-w-0 flex-1 break-all select-all font-mono text-xs font-medium text-ink">
                    {inviteUrl}
                  </code>
                  <CopyButton
                    value={inviteUrl}
                    variant="pill"
                    size="sm"
                    label="复制邀请链接"
                    toastMessage="已复制一次性直兑邀请链接"
                    fallbackMessage="剪贴板不可用，请选中上方完整链接手动复制"
                    onCopied={() => setInviteCopied(true)}
                  />
                </div>
                <p className="text-xs text-muted-foreground">
                  出于安全考虑，该直兑链接仅在此处展示一次；若遗失可撤销后重新生成。
                </p>
              </div>

              <DialogFooter>
                <Button
                  type="button"
                  variant="outline"
                  onClick={() => {
                    if (requiresManualLinkCopy && !inviteCopied) {
                      setPendingInviteAction('another');
                      return;
                    }
                    resetDraft();
                  }}
                >
                  继续邀请其他人
                </Button>
                <Button type="button" variant="highlight" onClick={() => handleOpenChange(false)}>
                  完成
                </Button>
              </DialogFooter>
            </>
          ) : (
            <>
              <DialogHeader>
                <DialogTitle>邀请新成员</DialogTitle>
                <DialogDescription>
                  可按邮箱精准邀请，或生成不限邮箱的一次性直兑链接（适用于手机号验证码登录成员）。
                </DialogDescription>
              </DialogHeader>
              <form className="space-y-4" onSubmit={handleSubmit(onValidSubmit)} noValidate>
                <div className="space-y-2">
                  <span className="block text-sm font-medium leading-none text-ink">邀请方式</span>
                  <div
                    role="radiogroup"
                    aria-label="邀请方式"
                    className="grid grid-cols-1 gap-2 sm:grid-cols-2"
                  >
                    <button
                      type="button"
                      role="radio"
                      aria-checked={mode === 'email'}
                      onClick={() => handleModeChange('email')}
                      className={cn(
                        'flex min-w-0 items-center gap-2 rounded-xl border-[1.25px] px-3 py-2 text-left text-xs font-semibold transition-colors cursor-pointer',
                        mode === 'email'
                          ? 'border-ink bg-hl-yellow/45 text-ink'
                          : 'border-border-soft bg-paper-warm/40 text-ink-secondary hover:border-ink/60',
                      )}
                    >
                      <Mail className="size-3.5 shrink-0" />
                      指定邮箱邀请
                    </button>
                    <button
                      type="button"
                      role="radio"
                      aria-checked={mode === 'link'}
                      onClick={() => handleModeChange('link')}
                      className={cn(
                        'flex min-w-0 items-center gap-2 rounded-xl border-[1.25px] px-3 py-2 text-left text-xs font-semibold transition-colors cursor-pointer',
                        mode === 'link'
                          ? 'border-ink bg-hl-yellow/45 text-ink'
                          : 'border-border-soft bg-paper-warm/40 text-ink-secondary hover:border-ink/60',
                      )}
                    >
                      <Link2 className="size-3.5 shrink-0" />
                      直兑链接（不限邮箱）
                    </button>
                  </div>
                </div>

                {mode === 'email' ? (
                  <div className="space-y-2">
                    <Label htmlFor="invite-email">受邀人邮箱</Label>
                    <Input
                      id="invite-email"
                      type="email"
                      required
                      autoFocus
                      placeholder="teammate@example.com"
                      aria-invalid={Boolean(errors.email)}
                      {...register('email', { onChange: () => setFormError(null) })}
                    />
                    {errors.email?.message && (
                      <p role="alert" className="text-xs font-medium text-stamp-red">
                        {errors.email.message}
                      </p>
                    )}
                  </div>
                ) : (
                  <div className="rounded-xl border border-dashed border-ink/40 bg-paper-warm/50 px-3 py-2.5 text-xs leading-relaxed text-ink-secondary">
                    无需填写邮箱。生成后将获得一条仅生效一次的专属直兑链接，手机号验证码登录或已登录其他方式的用户均可直接确认加入。
                  </div>
                )}

                <div className="space-y-2">
                  <span className="block text-sm font-medium leading-none text-ink">组织角色</span>
                  <div role="radiogroup" aria-label="组织角色" className="grid gap-2">
                    {roles.map((r) => {
                      const selected = role === r;
                      return (
                        <label
                          key={r}
                          className={cn(
                            'flex items-start gap-2.5 rounded-xl border-[1.25px] px-3 py-2 text-sm transition-colors cursor-pointer',
                            selected
                              ? 'border-ink bg-hl-yellow/40'
                              : 'border-border-soft bg-paper-warm/40 hover:border-ink/60',
                          )}
                        >
                          <input
                            type="radio"
                            name="invite-role"
                            value={r}
                            checked={selected}
                            onChange={() =>
                              setValue('role', r, { shouldDirty: true, shouldValidate: true })
                            }
                            className="mt-1 size-4 accent-ink"
                          />
                          <span className="min-w-0">
                            <span className="font-semibold text-ink">{ROLE_LABELS[r]}</span>
                            <span className="block text-xs text-ink-secondary">
                              {ROLE_DESCRIPTIONS[r]}
                            </span>
                          </span>
                        </label>
                      );
                    })}
                  </div>
                  {errors.role?.message && (
                    <p role="alert" className="text-xs font-medium text-stamp-red">
                      {errors.role.message}
                    </p>
                  )}
                </div>

                <div className="space-y-1.5">
                  <ExpirationPicker
                    id="invite-expires"
                    label="邀请有效期（可选）"
                    mode="create"
                    value={expiration}
                    onChange={(next) => {
                      setExpiration(next);
                      setExpiresAtError(null);
                    }}
                  />
                  {expiresAtError && (
                    <p role="alert" className="text-xs font-medium text-stamp-red">
                      {expiresAtError}
                    </p>
                  )}
                </div>

                {formError && (
                  <ErrorAlert compact message={formError.message} error={formError.error} />
                )}

                <DialogFooter>
                  <Button
                    type="button"
                    variant="outline"
                    disabled={createInvitation.isPending}
                    onClick={() => handleOpenChange(false)}
                  >
                    取消
                  </Button>
                  <Button type="submit" variant="highlight" disabled={createInvitation.isPending}>
                    {createInvitation.isPending
                      ? '提交中…'
                      : mode === 'email'
                        ? '发起邀请'
                        : '生成直兑链接'}
                  </Button>
                </DialogFooter>
              </form>
            </>
          )}
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={confirmDiscard}
        onOpenChange={setConfirmDiscard}
        destructive={false}
        title="放弃未保存的更改？"
        description="成员邀请草稿尚未提交，关闭后填写内容将会丢失。"
        confirmLabel="确认放弃"
        cancelLabel="继续编辑"
        onConfirm={closeDialog}
      />

      <ConfirmDialog
        open={pendingInviteAction !== null}
        onOpenChange={(nextOpen) => {
          if (!nextOpen) setPendingInviteAction(null);
        }}
        title="尚未复制一次性直兑链接，确认离开？"
        description="该邀请链接仅在此处展示一次，关闭或切换到下一条后将无法再次查看；若遗失需撤销后重新生成。"
        confirmLabel={pendingInviteAction === 'another' ? '继续邀请' : '确认关闭'}
        cancelLabel="返回复制"
        onConfirm={() => {
          const action = pendingInviteAction;
          if (action === 'close') {
            closeDialog();
          } else {
            resetDraft();
          }
        }}
      />
    </>
  );
}
