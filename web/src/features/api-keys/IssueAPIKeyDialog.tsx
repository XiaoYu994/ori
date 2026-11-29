import { useState } from 'react';
import { zodResolver } from '@hookform/resolvers/zod';
import { useForm } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { ConfirmDialog } from '@/components/ConfirmDialog';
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
import { APIError } from '@/lib/api-client';
import { MAX_API_KEY_NAME_BYTES } from '@/lib/constants';
import {
  applyServerFieldError,
  type FormError,
  hasControlChars,
  utf8ByteLength,
} from '@/lib/form-helpers';
import { ALL_API_KEY_SCOPES, type APIKeyScope, type IssuedAPIKey, useIssueAPIKey } from './api';

const SCOPE_TEMPLATES: ReadonlyArray<{ label: string; scopes: APIKeyScope[] }> = [
  { label: '只读（推荐）', scopes: ['links:read'] },
  { label: '短链读写', scopes: ['links:read', 'links:write'] },
  { label: '全量含统计', scopes: ['links:read', 'links:write', 'stats:read'] },
];

const apiKeyScopeSchema = z.enum(['links:read', 'links:write', 'stats:read']);

const issueAPIKeySchema = z.object({
  name: z
    .string()
    .refine((v) => !hasControlChars(v.trim()), '名称不能包含控制字符')
    .refine((v) => utf8ByteLength(v.trim()) <= MAX_API_KEY_NAME_BYTES, '名称过长，请精简后再试'),
  scopes: z.array(apiKeyScopeSchema).min(1, '请至少选择一项访问权限'),
});

type IssueAPIKeyFormValues = z.infer<typeof issueAPIKeySchema>;

interface IssueAPIKeyDialogProps {
  orgId: number;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onIssued: (issued: IssuedAPIKey) => void;
}

export function IssueAPIKeyDialog({ orgId, open, onOpenChange, onIssued }: IssueAPIKeyDialogProps) {
  const [expiration, setExpiration] = useState<ExpirationSelection>(() =>
    createInitialExpiration('create'),
  );
  const [expiresAtError, setExpiresAtError] = useState<string | null>(null);
  const [formError, setFormError] = useState<FormError | null>(null);
  const [confirmDiscard, setConfirmDiscard] = useState(false);
  const issueKey = useIssueAPIKey(orgId);

  const {
    register,
    watch,
    setValue,
    setError,
    reset,
    handleSubmit,
    formState: { errors, isDirty },
  } = useForm<IssueAPIKeyFormValues>({
    resolver: zodResolver(issueAPIKeySchema),
    defaultValues: { name: '', scopes: ['links:read'] },
  });

  const scopes = watch('scopes');
  const expirationDirty = expiration.kind !== 'never';

  function closeImmediately() {
    reset({ name: '', scopes: ['links:read'] });
    setExpiration(createInitialExpiration('create'));
    setExpiresAtError(null);
    setFormError(null);
    setConfirmDiscard(false);
    onOpenChange(false);
  }

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && issueKey.isPending) return;
    if (!nextOpen) {
      if (isDirty || expirationDirty) {
        setConfirmDiscard(true);
        return;
      }
      closeImmediately();
      return;
    }
    onOpenChange(true);
  }

  function toggleScope(scope: APIKeyScope) {
    const next = scopes.includes(scope)
      ? scopes.filter((item) => item !== scope)
      : [...scopes, scope];
    setValue('scopes', next, { shouldDirty: true, shouldValidate: true });
    setFormError(null);
  }

  async function onValidSubmit(values: IssueAPIKeyFormValues) {
    const exp = resolveExpiration(expiration);
    if (exp.action === 'error') {
      setExpiresAtError(exp.message);
      return;
    }
    setExpiresAtError(null);
    setFormError(null);
    const trimmedName = values.name.trim();
    try {
      const issued = await issueKey.mutateAsync({
        ...(trimmedName ? { name: trimmedName } : {}),
        scopes: values.scopes,
        ...(exp.action === 'set' ? { expires_at: exp.iso } : {}),
      });
      toast.success(
        issued.name ? `已创建 API Key「${issued.name}」` : `已创建 API Key #${issued.id}`,
      );
      closeImmediately();
      onIssued(issued);
    } catch (err) {
      if (err instanceof APIError && err.field === 'expires_at') {
        setExpiresAtError(err.message);
        return;
      }
      setFormError(applyServerFieldError(err, setError, ['name', 'scopes']));
    }
  }

  return (
    <>
      <Dialog open={open} onOpenChange={handleOpenChange}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>创建组织 API{'\u00A0'}Key</DialogTitle>
            <DialogDescription>仅用于调用短链与统计接口，无成员或密钥管理权限。</DialogDescription>
          </DialogHeader>
          <form className="space-y-4" onSubmit={handleSubmit(onValidSubmit)} noValidate>
            <div className="space-y-2">
              <Label htmlFor="apikey-name">名称 / 备注（可选）</Label>
              <Input
                id="apikey-name"
                placeholder="例如：生产构建部署、数据分析脚本"
                aria-invalid={Boolean(errors.name)}
                {...register('name', { onChange: () => setFormError(null) })}
              />
              {errors.name?.message && (
                <p role="alert" className="text-xs font-medium text-stamp-red">
                  {errors.name.message}
                </p>
              )}
            </div>

            <div className="space-y-2">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <span className="text-sm font-medium leading-none text-ink">访问权限</span>
                <div className="flex flex-wrap gap-1">
                  {SCOPE_TEMPLATES.map((tpl) => {
                    const isActive =
                      tpl.scopes.length === scopes.length &&
                      tpl.scopes.every((s) => scopes.includes(s));
                    return (
                      <button
                        key={tpl.label}
                        type="button"
                        aria-pressed={isActive}
                        onClick={() =>
                          setValue('scopes', [...tpl.scopes], {
                            shouldDirty: true,
                            shouldValidate: true,
                          })
                        }
                        className={
                          isActive
                            ? 'cursor-pointer rounded-md border border-ink bg-hl-yellow px-2 py-0.5 text-xs font-semibold text-ink'
                            : 'cursor-pointer rounded-md border border-ink/40 bg-paper-warm px-2 py-0.5 text-xs font-medium text-ink-secondary hover:border-ink hover:text-ink'
                        }
                      >
                        {tpl.label}
                      </button>
                    );
                  })}
                </div>
              </div>
              <div className="space-y-2 rounded-xl border-[1.25px] border-ink/60 bg-paper-warm/50 p-3">
                {ALL_API_KEY_SCOPES.map((item) => (
                  <label
                    key={item.value}
                    className="flex items-start gap-2.5 text-sm cursor-pointer"
                  >
                    <input
                      type="checkbox"
                      className="mt-0.5 size-4 rounded border-ink accent-ink"
                      checked={scopes.includes(item.value)}
                      onChange={() => toggleScope(item.value)}
                    />
                    <span>
                      <span className="font-mono text-xs font-bold text-ink">{item.title}</span>
                      <span className="block text-xs text-ink-secondary">{item.description}</span>
                    </span>
                  </label>
                ))}
              </div>
              {errors.scopes?.message && (
                <p role="alert" className="text-xs font-medium text-stamp-red">
                  {errors.scopes.message}
                </p>
              )}
            </div>

            <div className="space-y-1.5">
              <ExpirationPicker
                id="apikey-expires"
                label="密钥有效期（可选）"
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
                disabled={issueKey.isPending}
                onClick={() => handleOpenChange(false)}
              >
                取消
              </Button>
              <Button type="submit" variant="highlight" disabled={issueKey.isPending}>
                {issueKey.isPending ? '创建中…' : '确认创建'}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={confirmDiscard}
        onOpenChange={setConfirmDiscard}
        title="放弃未保存的更改？"
        description="API Key 配置尚未提交，关闭后已填写内容将会丢失。"
        confirmLabel="确认放弃"
        cancelLabel="继续编辑"
        onConfirm={closeImmediately}
      />
    </>
  );
}
