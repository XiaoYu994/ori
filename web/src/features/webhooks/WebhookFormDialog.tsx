import { useState } from 'react';
import { zodResolver } from '@hookform/resolvers/zod';
import { useForm } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { ErrorAlert } from '@/components/ErrorAlert';
import { OneTimeSecretLeaveConfirm, OneTimeSecretView } from '@/components/OneTimeSecretDialog';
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
import { MAX_WEBHOOK_DESCRIPTION_BYTES } from '@/lib/constants';
import {
  applyServerFieldError,
  type FormError,
  hasControlChars,
  utf8ByteLength,
} from '@/lib/form-helpers';
import {
  ALL_WEBHOOK_EVENTS,
  formatWebhookLabel,
  useCreateWebhook,
  useUpdateWebhook,
  type WebhookEvent,
  type WebhookSubscription,
  type WebhookWithSecret,
} from './api';

const webhookEventSchema = z.enum([
  'link.created',
  'link.updated',
  'link.deleted',
  'link.restored',
  'link.banned',
  'link.unbanned',
]);

function sameEventSet(a: readonly WebhookEvent[], b: readonly WebhookEvent[]): boolean {
  if (a.length !== b.length) return false;
  const setA = new Set(a);
  return b.every((ev) => setA.has(ev));
}

function validHTTPURL(raw: string): boolean {
  try {
    const u = new URL(raw);
    return (u.protocol === 'http:' || u.protocol === 'https:') && utf8ByteLength(raw) <= 2048;
  } catch {
    return false;
  }
}

const webhookFormSchema = z.object({
  url: z
    .string()
    .refine((v) => v.trim().length > 0, '请输入接收通知的网址')
    .refine((v) => validHTTPURL(v.trim()), '请输入有效的 http/https 回调地址（不超过 2048 字节）'),
  description: z
    .string()
    .refine((v) => !hasControlChars(v.trim()), '备注不能包含控制字符')
    .refine(
      (v) => utf8ByteLength(v.trim()) <= MAX_WEBHOOK_DESCRIPTION_BYTES,
      '备注过长，请精简后再试',
    ),
  events: z.array(webhookEventSchema).min(1, '请至少选择一个订阅事件'),
});

type WebhookFormValues = z.infer<typeof webhookFormSchema>;

interface WebhookFormDialogProps {
  orgId: number;
  open: boolean;
  editing: WebhookSubscription | null;
  onOpenChange: (open: boolean) => void;
  onCreated?: (created: WebhookWithSecret) => void;
}

export function WebhookFormDialog({
  orgId,
  open,
  editing,
  onOpenChange,
  onCreated,
}: WebhookFormDialogProps) {
  const isEditing = editing !== null;
  const [formError, setFormError] = useState<FormError | null>(null);
  const [confirmDiscard, setConfirmDiscard] = useState(false);
  const [createdSecret, setCreatedSecret] = useState<WebhookWithSecret | null>(null);
  const [secretCopied, setSecretCopied] = useState(false);
  const [confirmLeaveSecret, setConfirmLeaveSecret] = useState(false);

  const createWebhook = useCreateWebhook(orgId);
  const updateWebhook = useUpdateWebhook(orgId);
  const isPending = createWebhook.isPending || updateWebhook.isPending;

  const defaultValues: WebhookFormValues = {
    url: editing?.url ?? '',
    description: editing?.description ?? '',
    events: editing?.events ?? ALL_WEBHOOK_EVENTS.map((item) => item.value),
  };

  const {
    register,
    watch,
    setValue,
    setError,
    handleSubmit,
    formState: { errors, isDirty },
  } = useForm<WebhookFormValues>({
    resolver: zodResolver(webhookFormSchema),
    defaultValues,
  });

  const events = watch('events');

  function toggleEvent(ev: WebhookEvent) {
    const next = events.includes(ev) ? events.filter((item) => item !== ev) : [...events, ev];
    setValue('events', next, { shouldDirty: true, shouldValidate: true });
    setFormError(null);
  }

  function handleRequestSecretClose() {
    if (!secretCopied) {
      setConfirmLeaveSecret(true);
      return;
    }
    onOpenChange(false);
  }

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && isPending) return;
    if (!nextOpen) {
      if (createdSecret) {
        handleRequestSecretClose();
        return;
      }
      if (isDirty) {
        setConfirmDiscard(true);
        return;
      }
    }
    onOpenChange(nextOpen);
  }

  async function onValidSubmit(values: WebhookFormValues) {
    const trimmedUrl = values.url.trim();
    const trimmedDesc = values.description.trim();
    setFormError(null);
    try {
      if (isEditing && editing) {
        const patch: {
          id: number;
          url?: string;
          description?: string;
          events?: WebhookEvent[];
        } = { id: editing.id };
        let hasChanges = false;
        if (trimmedUrl !== editing.url) {
          patch.url = trimmedUrl;
          hasChanges = true;
        }
        if (trimmedDesc !== (editing.description ?? '')) {
          patch.description = trimmedDesc;
          hasChanges = true;
        }
        if (!sameEventSet(values.events, editing.events)) {
          patch.events = values.events;
          hasChanges = true;
        }
        if (!hasChanges) {
          onOpenChange(false);
          return;
        }
        const updated = await updateWebhook.mutateAsync(patch);
        toast.success(`已更新 Webhook「${formatWebhookLabel(updated)}」`);
        onOpenChange(false);
      } else {
        const created = await createWebhook.mutateAsync({
          url: trimmedUrl,
          ...(trimmedDesc ? { description: trimmedDesc } : {}),
          events: values.events,
        });
        toast.success(`已创建 Webhook「${formatWebhookLabel(created)}」`);
        setCreatedSecret(created);
        setSecretCopied(false);
        setConfirmLeaveSecret(false);
        onCreated?.(created);
      }
    } catch (err) {
      setFormError(applyServerFieldError(err, setError, ['url', 'description', 'events']));
    }
  }

  return (
    <>
      <Dialog open={open} onOpenChange={handleOpenChange}>
        <DialogContent
          className="max-w-lg"
          onInteractOutside={(e) => {
            if (createdSecret) e.preventDefault();
          }}
        >
          {createdSecret ? (
            <OneTimeSecretView
              key={createdSecret.secret}
              title={`请立即保存 Webhook「${formatWebhookLabel(createdSecret)}」的签名密钥`}
              description={
                <>
                  明文密钥仅在创建或更换时展示一次。接收端可通过请求头{' '}
                  <code className="font-mono text-ink">
                    X-Ori-Signature: t=&lt;unix&gt;,v1=&lt;hex&gt;
                  </code>{' '}
                  校验推送来源与内容完整性。
                </>
              }
              secret={createdSecret.secret}
              secretTestId="webhook-plaintext-secret"
              copyLabel="复制密钥"
              copyToastMessage="已复制 Webhook 签名密钥"
              copied={secretCopied}
              onCopied={() => setSecretCopied(true)}
              onRequestClose={handleRequestSecretClose}
            />
          ) : (
            <>
              <DialogHeader>
                <DialogTitle>
                  {isEditing && editing
                    ? `编辑 Webhook「${formatWebhookLabel(editing)}」`
                    : '添加 Webhook 订阅'}
                </DialogTitle>
                <DialogDescription>建议使用 HTTPS 地址，不支持重定向与内网地址。</DialogDescription>
              </DialogHeader>
              <form className="space-y-4" onSubmit={handleSubmit(onValidSubmit)} noValidate>
                <div className="space-y-2">
                  <Label htmlFor="webhook-url">接收通知地址</Label>
                  <Input
                    id="webhook-url"
                    type="url"
                    placeholder="https://hooks.example.com/ori"
                    aria-invalid={Boolean(errors.url)}
                    {...register('url', { onChange: () => setFormError(null) })}
                  />
                  {errors.url?.message && (
                    <p role="alert" className="text-xs font-medium text-stamp-red">
                      {errors.url.message}
                    </p>
                  )}
                </div>

                <div className="space-y-2">
                  <Label htmlFor="webhook-description">备注（可选）</Label>
                  <Input
                    id="webhook-description"
                    placeholder="例如：生产安全风控同步、BI 事件入库"
                    aria-invalid={Boolean(errors.description)}
                    {...register('description', { onChange: () => setFormError(null) })}
                  />
                  {errors.description?.message && (
                    <p role="alert" className="text-xs font-medium text-stamp-red">
                      {errors.description.message}
                    </p>
                  )}
                </div>

                <div className="space-y-2">
                  <span className="block text-sm font-medium leading-none text-ink">订阅事件</span>
                  <div className="space-y-2 rounded-xl border-[1.25px] border-ink/60 bg-paper-warm/50 p-3">
                    {ALL_WEBHOOK_EVENTS.map((item) => (
                      <label
                        key={item.value}
                        className="flex cursor-pointer items-start gap-2.5 text-sm"
                      >
                        <input
                          type="checkbox"
                          className="mt-0.5 size-4 rounded border-ink accent-ink"
                          checked={events.includes(item.value)}
                          onChange={() => toggleEvent(item.value)}
                        />
                        <span>
                          <span className="font-mono text-xs font-bold text-ink">{item.label}</span>
                          <span className="block text-xs text-ink-secondary">
                            {item.description}
                          </span>
                        </span>
                      </label>
                    ))}
                  </div>
                  {errors.events?.message && (
                    <p role="alert" className="text-xs font-medium text-stamp-red">
                      {errors.events.message}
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
                    disabled={isPending}
                    onClick={() => handleOpenChange(false)}
                  >
                    取消
                  </Button>
                  <Button type="submit" variant="highlight" disabled={isPending}>
                    {isPending ? '保存中…' : isEditing ? '保存修改' : '确认创建'}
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
        description="Webhook 订阅表单包含未保存修改，关闭后修改将会丢失。"
        confirmLabel="确认放弃"
        cancelLabel="继续编辑"
        onConfirm={() => {
          setConfirmDiscard(false);
          onOpenChange(false);
        }}
      />

      <OneTimeSecretLeaveConfirm
        open={confirmLeaveSecret}
        onOpenChange={setConfirmLeaveSecret}
        title="尚未复制签名密钥，确认关闭？"
        description="该签名密钥仅在创建时展示一次，关闭后将无法再次查看；若遗失可通过「更换签名密钥」重新生成。"
        onConfirm={() => {
          setConfirmLeaveSecret(false);
          onOpenChange(false);
        }}
      />
    </>
  );
}
