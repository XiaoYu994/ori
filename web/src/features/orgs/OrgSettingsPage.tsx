import { type FormEvent, useState } from 'react';
import { AlertTriangle, LogOut } from 'lucide-react';
import { useNavigate } from 'react-router';
import { toast } from 'sonner';
import { useCurrentOrg } from '@/app/org-context';
import { routes } from '@/app/routes';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { ErrorAlert } from '@/components/ErrorAlert';
import { PageHeader } from '@/components/PageHeader';
import { StampAvatar } from '@/components/StampAvatar';
import { Badge } from '@/components/ui/badge';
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
import { ROLE_LABELS } from '@/features/auth/permissions';
import { getErrorMessage } from '@/lib/api-client';
import { MAX_ORG_NAME_BYTES } from '@/lib/constants';
import { type FormError, formErrorFrom, hasControlChars, utf8ByteLength } from '@/lib/form-helpers';
import { useDocumentTitle } from '@/lib/use-document-title';
import { useDeleteOrg, useLeaveOrg, useOrgOwnerCount, useUpdateOrg } from './api';

function RenameOrgForm({
  orgId,
  initialName,
  isOwner,
}: {
  orgId: number;
  initialName: string;
  isOwner: boolean;
}) {
  const [name, setName] = useState(initialName);
  const [formError, setFormError] = useState<FormError | null>(null);
  const updateOrg = useUpdateOrg(orgId);

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!isOwner) return;
    const trimmed = name.trim();
    if (!trimmed) {
      setFormError({ message: '组织名称不能为空' });
      return;
    }
    if (hasControlChars(trimmed)) {
      setFormError({ message: '组织名称不能包含控制字符' });
      return;
    }
    if (utf8ByteLength(trimmed) > MAX_ORG_NAME_BYTES) {
      setFormError({ message: `组织名称长度不能超过 ${MAX_ORG_NAME_BYTES} 字节` });
      return;
    }
    setFormError(null);
    try {
      const updated = await updateOrg.mutateAsync(trimmed);
      setName(updated.name);
      toast.success(`组织名称已更新为「${updated.name}」`);
    } catch (err) {
      setFormError(formErrorFrom(err));
    }
  }

  const unchanged = name.trim() === initialName.trim();

  if (!isOwner) {
    return (
      <div className="space-y-1.5">
        <div className="text-xs font-medium text-muted-foreground">组织名称</div>
        <div className="text-sm font-semibold text-ink">{initialName}</div>
        <p className="text-xs text-muted-foreground">仅组织所有者可以修改组织名称。</p>
      </div>
    );
  }

  return (
    <form className="space-y-3" onSubmit={handleSubmit} noValidate>
      <div className="space-y-1.5">
        <Label htmlFor="org-settings-name">组织名称</Label>
        <div className="flex flex-col gap-2 sm:flex-row">
          <Input
            id="org-settings-name"
            name="orgName"
            placeholder="输入组织名称"
            className="sm:max-w-sm"
            aria-invalid={Boolean(formError)}
            value={name}
            onChange={(e) => {
              setName(e.target.value);
              setFormError(null);
            }}
          />
          <Button
            type="submit"
            variant="highlight"
            disabled={updateOrg.isPending || unchanged || !name.trim()}
          >
            {updateOrg.isPending ? '保存中…' : '保存名称'}
          </Button>
        </div>
      </div>
      {formError && <ErrorAlert compact message={formError.message} error={formError.error} />}
    </form>
  );
}

function DeleteOrgDialog({
  open,
  onOpenChange,
  orgName,
  pending,
  error,
  onClearError,
  onConfirm,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  orgName: string;
  pending: boolean;
  error: FormError | null;
  onClearError: () => void;
  onConfirm: (confirmName: string) => Promise<void>;
}) {
  const [confirmInput, setConfirmInput] = useState('');
  const exactMatch = confirmInput === orgName;

  function handleOpenChange(next: boolean) {
    if (!next && pending) return;
    if (!next) {
      setConfirmInput('');
      onClearError();
    }
    onOpenChange(next);
  }

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!exactMatch || pending) return;
    await onConfirm(confirmInput);
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>解散组织「{orgName}」</DialogTitle>
          <DialogDescription>
            此操作不可撤销。组织解散后，所有活跃短链将立即停止跳转，所有 API Key、Webhook
            与待加入邀请将被停用或撤销。
          </DialogDescription>
        </DialogHeader>
        <form className="space-y-4" onSubmit={handleSubmit} noValidate>
          <div className="space-y-2">
            <Label htmlFor="delete-org-confirm">
              请输入组织名称 <strong className="font-mono text-ink">{orgName}</strong> 以确认解散
            </Label>
            <Input
              id="delete-org-confirm"
              name="confirmName"
              placeholder={orgName}
              autoComplete="off"
              value={confirmInput}
              onChange={(e) => {
                setConfirmInput(e.target.value);
                onClearError();
              }}
            />
          </div>
          {error && <ErrorAlert compact message={error.message} error={error.error} />}
          <DialogFooter>
            <Button
              type="button"
              variant="outline"
              disabled={pending}
              onClick={() => handleOpenChange(false)}
            >
              取消
            </Button>
            <Button type="submit" variant="destructive" disabled={!exactMatch || pending}>
              {pending ? '解散中…' : '确认解散组织'}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

export function OrgSettingsPage() {
  const { org, organizations } = useCurrentOrg();
  const navigate = useNavigate();
  const isOwner = org.role === 'owner';

  useDocumentTitle(`组织设置 · ${org.name}`);

  const ownerCountQuery = useOrgOwnerCount(org.id, isOwner);
  const leaveOrg = useLeaveOrg(org.id);
  const deleteOrg = useDeleteOrg(org.id);

  const [leaveConfirmOpen, setLeaveConfirmOpen] = useState(false);
  const [deleteDialogOpen, setDeleteDialogOpen] = useState(false);
  const [deleteError, setDeleteError] = useState<FormError | null>(null);

  const isSoleOwner = isOwner && ownerCountQuery.data !== undefined && ownerCountQuery.data <= 1;

  function navigateAfterExit() {
    const nextOrg = organizations.find((item) => item.id !== org.id);
    if (nextOrg) {
      void navigate(routes.orgLinks(nextOrg.id), { replace: true });
      return;
    }
    void navigate(routes.onboarding(), { replace: true });
  }

  async function handleConfirmLeave() {
    try {
      await leaveOrg.mutateAsync();
      toast.success(`已退出组织「${org.name}」`);
      setLeaveConfirmOpen(false);
      navigateAfterExit();
    } catch (err) {
      toast.error(getErrorMessage(err));
    }
  }

  async function handleConfirmDelete(confirmName: string) {
    setDeleteError(null);
    try {
      await deleteOrg.mutateAsync(confirmName);
      toast.success(`已解散组织「${org.name}」`);
      setDeleteDialogOpen(false);
      navigateAfterExit();
    } catch (err) {
      setDeleteError(formErrorFrom(err));
    }
  }

  return (
    <div className="mx-auto max-w-3xl space-y-8">
      <PageHeader title="组织设置" />

      <section className="space-y-3">
        <h2 className="text-base font-semibold text-ink">基本资料</h2>
        <div className="ink-box divide-y divide-border-soft bg-card">
          <div className="flex flex-wrap items-center justify-between gap-4 p-5">
            <div className="flex min-w-0 items-center gap-3.5">
              <StampAvatar seed={`org-${org.id}-${org.name}`} label={org.name} size="md" />
              <div className="min-w-0 space-y-1">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="truncate text-base font-bold text-ink" title={org.name}>
                    {org.name}
                  </span>
                  <Badge variant="secondary">{ROLE_LABELS[org.role]}</Badge>
                </div>
                <div className="text-xs text-muted-foreground">
                  管理当前组织的展示名称与成员归属设置。
                </div>
              </div>
            </div>
          </div>

          <div className="p-5">
            <RenameOrgForm
              key={`${org.id}-${org.name}`}
              orgId={org.id}
              initialName={org.name}
              isOwner={isOwner}
            />
          </div>
        </div>
      </section>

      <section className="space-y-3">
        <h2 className="text-base font-semibold text-ink">成员资格</h2>
        <div className="ink-box bg-card p-5">
          <div className="flex flex-col justify-between gap-4 sm:flex-row sm:items-center">
            <div className="space-y-1">
              <div className="text-sm font-semibold text-ink">退出当前组织</div>
              <p className="text-xs text-muted-foreground">
                {isSoleOwner
                  ? '你是当前组织的唯一所有者，请先在成员管理中转让所有者角色后再退出，或直接解散组织。'
                  : '退出后你将失去对该组织短链、统计与 API Key 的访问权限，如需重新加入需由管理员再次邀请。'}
              </p>
            </div>
            <Button
              type="button"
              variant="destructiveOutline"
              size="sm"
              className="shrink-0 self-start sm:self-center"
              disabled={isSoleOwner || leaveOrg.isPending}
              onClick={() => setLeaveConfirmOpen(true)}
            >
              <LogOut className="size-3.5" />
              退出组织
            </Button>
          </div>
        </div>
      </section>

      {isOwner && (
        <section className="space-y-3">
          <div className="flex items-center gap-2">
            <AlertTriangle className="size-4 text-stamp-red" aria-hidden="true" />
            <h2 className="text-base font-semibold text-stamp-red">危险操作</h2>
          </div>
          <div className="ink-box border-stamp-red/75 bg-card p-5">
            <div className="flex flex-col justify-between gap-4 sm:flex-row sm:items-center">
              <div className="space-y-1">
                <div className="text-sm font-semibold text-ink">解散组织</div>
                <p className="text-xs text-muted-foreground">
                  永久解散当前组织并立即使全部活跃短链失效，同时吊销所有 API Key、停用 Webhook
                  与撤销待加入邀请。
                </p>
              </div>
              <Button
                type="button"
                variant="destructiveOutline"
                size="sm"
                className="shrink-0 self-start sm:self-center"
                disabled={deleteOrg.isPending}
                onClick={() => {
                  setDeleteError(null);
                  setDeleteDialogOpen(true);
                }}
              >
                解散组织
              </Button>
            </div>
          </div>
        </section>
      )}

      <ConfirmDialog
        open={leaveConfirmOpen}
        onOpenChange={(open) => {
          if (!open && !leaveOrg.isPending) setLeaveConfirmOpen(false);
        }}
        title={`确认退出「${org.name}」？`}
        description="退出后你将无法继续访问该组织下的短链与数据，如需返回需要重新受邀加入。"
        confirmLabel="确认退出"
        pending={leaveOrg.isPending}
        onConfirm={handleConfirmLeave}
      />

      {isOwner && (
        <DeleteOrgDialog
          key={`${org.id}-${deleteDialogOpen ? 'open' : 'closed'}`}
          open={deleteDialogOpen}
          onOpenChange={setDeleteDialogOpen}
          orgName={org.name}
          pending={deleteOrg.isPending}
          error={deleteError}
          onClearError={() => setDeleteError(null)}
          onConfirm={handleConfirmDelete}
        />
      )}
    </div>
  );
}
