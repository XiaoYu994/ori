import { type FormEvent, useState } from 'react';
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
import { getErrorMessage } from '@/lib/api-client';
import { MAX_ORG_NAME_BYTES, MAX_OWNED_ORGS } from '@/lib/constants';
import { type CreatedOrg, useCreateOrg } from './api';

const utf8Encoder = new TextEncoder();

interface CreateOrgDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated: (org: CreatedOrg) => void;
}

export function CreateOrgDialog({ open, onOpenChange, onCreated }: CreateOrgDialogProps) {
  const [name, setName] = useState('');
  const [formError, setFormError] = useState<string | null>(null);
  const createOrg = useCreateOrg();

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && createOrg.isPending) return;
    if (!nextOpen) {
      setName('');
      setFormError(null);
    }
    onOpenChange(nextOpen);
  }

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    const trimmed = name.trim();
    if (!trimmed) {
      setFormError('请输入组织名称');
      return;
    }
    if (utf8Encoder.encode(trimmed).length > MAX_ORG_NAME_BYTES) {
      setFormError('组织名称过长，请精简后再试');
      return;
    }
    setFormError(null);
    try {
      const created = await createOrg.mutateAsync(trimmed);
      toast.success(`已创建组织「${created.name}」`);
      setName('');
      setFormError(null);
      onOpenChange(false);
      onCreated(created);
    } catch (err) {
      setFormError(getErrorMessage(err));
    }
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>新建组织</DialogTitle>
          <DialogDescription className="sr-only">
            创建一个隔离的短链与团队工作空间。
          </DialogDescription>
        </DialogHeader>
        <form className="space-y-4" onSubmit={handleSubmit} noValidate>
          <div className="space-y-2">
            <Label htmlFor="create-org-name">组织名称</Label>
            <Input
              id="create-org-name"
              placeholder="例如：Acme Corp"
              autoFocus
              required
              value={name}
              onChange={(e) => setName(e.target.value)}
            />
            <p className="text-xs text-muted-foreground">
              每个账号最多作为所有者拥有 {MAX_OWNED_ORGS} 个组织。
            </p>
          </div>
          {formError && <ErrorAlert compact message={formError} />}
          <DialogFooter>
            <Button
              variant="outline"
              disabled={createOrg.isPending}
              onClick={() => handleOpenChange(false)}
            >
              取消
            </Button>
            <Button type="submit" variant="highlight" disabled={createOrg.isPending}>
              {createOrg.isPending ? '创建中…' : '创建组织'}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
