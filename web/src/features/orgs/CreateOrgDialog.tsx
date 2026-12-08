import { useState } from 'react';
import { zodResolver } from '@hookform/resolvers/zod';
import { useForm } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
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
import { MAX_ORG_NAME_BYTES, MAX_OWNED_ORGS } from '@/lib/constants';
import {
  applyServerFieldError,
  type FormError,
  hasControlChars,
  utf8ByteLength,
} from '@/lib/form-helpers';
import { useDraftIdempotencyKey } from '@/lib/use-idempotency-key';
import { type CreatedOrg, useCreateOrg } from './api';

const createOrgSchema = z.object({
  name: z
    .string()
    .refine((v) => v.trim().length > 0, '请输入组织名称')
    .refine((v) => !hasControlChars(v.trim()), '组织名称不能包含控制字符')
    .refine((v) => utf8ByteLength(v.trim()) <= MAX_ORG_NAME_BYTES, '组织名称过长，请精简后再试'),
});

type CreateOrgFormValues = z.infer<typeof createOrgSchema>;

interface CreateOrgDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated: (org: CreatedOrg) => void;
}

export function CreateOrgDialog({ open, onOpenChange, onCreated }: CreateOrgDialogProps) {
  const [formError, setFormError] = useState<FormError | null>(null);
  const [confirmDiscard, setConfirmDiscard] = useState(false);
  const createOrg = useCreateOrg();
  const idem = useDraftIdempotencyKey();

  const {
    register,
    handleSubmit,
    setError,
    reset,
    formState: { errors, isDirty },
  } = useForm<CreateOrgFormValues>({
    resolver: zodResolver(createOrgSchema),
    defaultValues: { name: '' },
  });

  function closeImmediately() {
    reset({ name: '' });
    setFormError(null);
    setConfirmDiscard(false);
    idem.reset();
    onOpenChange(false);
  }

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && createOrg.isPending) return;
    if (!nextOpen) {
      if (isDirty) {
        setConfirmDiscard(true);
        return;
      }
      closeImmediately();
      return;
    }
    onOpenChange(true);
  }

  async function onValidSubmit(values: CreateOrgFormValues) {
    const trimmed = values.name.trim();
    setFormError(null);
    try {
      const created = await createOrg.mutateAsync({
        name: trimmed,
        idempotencyKey: idem.getKey(trimmed),
      });
      toast.success(`已创建组织「${created.name}」`);
      closeImmediately();
      onCreated(created);
    } catch (err) {
      setFormError(applyServerFieldError(err, setError, ['name']));
    }
  }

  return (
    <>
      <Dialog open={open} onOpenChange={handleOpenChange}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>新建组织</DialogTitle>
            <DialogDescription className="sr-only">
              创建一个隔离的短链与团队工作空间。
            </DialogDescription>
          </DialogHeader>
          <form className="space-y-4" onSubmit={handleSubmit(onValidSubmit)} noValidate>
            <div className="space-y-2">
              <Label htmlFor="create-org-name">组织名称</Label>
              <Input
                id="create-org-name"
                placeholder="例如：Acme Corp"
                autoFocus
                required
                aria-invalid={Boolean(errors.name)}
                {...register('name', {
                  onChange: () => setFormError(null),
                })}
              />
              {errors.name?.message && (
                <p role="alert" className="text-xs font-medium text-stamp-red">
                  {errors.name.message}
                </p>
              )}
              <p className="text-xs text-muted-foreground">
                每个账号最多作为所有者拥有 {MAX_OWNED_ORGS} 个组织。
              </p>
            </div>
            {formError && (
              <ErrorAlert compact message={formError.message} error={formError.error} />
            )}
            <DialogFooter>
              <Button
                type="button"
                variant="outline"
                disabled={createOrg.isPending}
                onClick={closeImmediately}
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

      <ConfirmDialog
        open={confirmDiscard}
        onOpenChange={setConfirmDiscard}
        destructive={false}
        title="放弃未保存的更改？"
        description="新建组织表单包含尚未保存的内容，关闭后输入将会丢失。"
        confirmLabel="确认放弃"
        cancelLabel="继续编辑"
        onConfirm={closeImmediately}
      />
    </>
  );
}
