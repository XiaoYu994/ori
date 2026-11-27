import { type FormEvent, useState } from 'react';
import { Link2, Mail } from 'lucide-react';
import { toast } from 'sonner';
import { routes } from '@/app/routes';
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
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { type CreatedInvitation, useCreateInvitation } from './api';

type InviteMode = 'email' | 'link';

const ROLE_DESCRIPTIONS: Record<Role, string> = {
  owner: '完全控制组织、成员、API\u00A0Key、Webhook 与审计日志',
  admin: '管理成员（除所有者）、短链、API\u00A0Key、Webhook 与审计日志',
  member: '创建、编辑、停用与删除短链，查看点击统计',
  viewer: '仅可浏览短链列表、访问统计与成员名单',
};

interface InviteMemberDialogProps {
  orgId: number;
  actorRole: Role;
  open: boolean;
  onOpenChange: (open: boolean) => void;
}

export function InviteMemberDialog({
  orgId,
  actorRole,
  open,
  onOpenChange,
}: InviteMemberDialogProps) {
  const [mode, setMode] = useState<InviteMode>('email');
  const [email, setEmail] = useState('');
  const [role, setRole] = useState<Role>('member');
  const [expiration, setExpiration] = useState<ExpirationSelection>(() =>
    createInitialExpiration('create'),
  );
  const [formError, setFormError] = useState<string | null>(null);
  const [createdInv, setCreatedInv] = useState<CreatedInvitation | null>(null);

  const emailEnabled = useEmailEnabled(open);
  const createInvitation = useCreateInvitation(orgId);
  const roles = assignableRolesFor(actorRole);

  function resetDraft() {
    setMode('email');
    setEmail('');
    setRole('member');
    setExpiration(createInitialExpiration('create'));
    setFormError(null);
    setCreatedInv(null);
  }

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && createInvitation.isPending) return;
    if (!nextOpen) {
      resetDraft();
    }
    onOpenChange(nextOpen);
  }

  function handleModeChange(nextMode: InviteMode) {
    setMode(nextMode);
    setFormError(null);
  }

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    const trimmed = email.trim();
    if (mode === 'email' && !trimmed) {
      setFormError('请输入受邀邮箱');
      return;
    }
    const exp = resolveExpiration(expiration);
    if (exp.action === 'error') {
      setFormError(exp.message);
      return;
    }
    setFormError(null);
    try {
      const created = await createInvitation.mutateAsync({
        ...(mode === 'email' ? { email: trimmed } : {}),
        role,
        ...(exp.action === 'set' ? { expires_at: exp.iso } : {}),
      });
      toast.success(
        created.email ? `已登记对 ${created.email} 的邀请` : '已生成一次性直兑邀请链接',
      );
      setCreatedInv(created);
    } catch (err) {
      setFormError(getErrorMessage(err));
    }
  }

  const inviteUrl = createdInv
    ? `${window.location.origin}${routes.invitationAccept(createdInv.invite_token)}`
    : '';

  return (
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
                          ；对方使用该已验证邮箱登录后也可自动以 {ROLE_LABELS[createdInv.role]}{' '}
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
              <div className="flex items-center gap-2 rounded-xl border-[1.25px] border-ink bg-paper-warm/60 px-3 py-2.5">
                <code className="min-w-0 flex-1 truncate font-mono text-xs font-medium text-ink">
                  {inviteUrl}
                </code>
                <CopyButton
                  value={inviteUrl}
                  variant="pill"
                  size="sm"
                  label="复制邀请链接"
                  toastMessage="已复制一次性直兑邀请链接"
                />
              </div>
              <p className="text-xs text-muted-foreground">
                出于安全考虑，该直兑链接仅在此处展示一次；若遗失可撤销后重新生成。
              </p>
            </div>

            <DialogFooter>
              <Button
                variant="outline"
                onClick={() => {
                  setCreatedInv(null);
                  setEmail('');
                  setExpiration(createInitialExpiration('create'));
                }}
              >
                继续邀请其他人
              </Button>
              <Button variant="highlight" onClick={() => handleOpenChange(false)}>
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
            <form className="space-y-4" onSubmit={handleSubmit} noValidate>
              <div className="space-y-2">
                <span className="block text-sm font-medium leading-none text-ink">邀请方式</span>
                <div role="radiogroup" aria-label="邀请方式" className="grid grid-cols-2 gap-2">
                  <button
                    type="button"
                    role="radio"
                    aria-checked={mode === 'email'}
                    onClick={() => handleModeChange('email')}
                    className={cn(
                      'flex items-center gap-2 rounded-xl border-[1.25px] px-3 py-2 text-left text-xs font-semibold transition-colors cursor-pointer',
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
                      'flex items-center gap-2 rounded-xl border-[1.25px] px-3 py-2 text-left text-xs font-semibold transition-colors cursor-pointer',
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
                    value={email}
                    onChange={(e) => setEmail(e.target.value)}
                  />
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
                          onChange={() => setRole(r)}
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
              </div>

              <ExpirationPicker
                id="invite-expires"
                label="邀请有效期（可选）"
                mode="create"
                value={expiration}
                onChange={setExpiration}
              />

              {formError && <ErrorAlert compact message={formError} />}

              <DialogFooter>
                <Button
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
  );
}
