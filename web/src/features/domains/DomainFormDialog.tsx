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
import { applyServerFieldError, type FormError, utf8ByteLength } from '@/lib/form-helpers';
import { useDraftIdempotencyKey } from '@/lib/use-idempotency-key';
import { type CustomDomain, useCreateDomain } from './api';

const DOMAIN_HOST_RE =
  /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$/;

function isValidDomainHost(raw: string): boolean {
  const normalized = raw.trim().toLowerCase().replace(/\.+$/, '');
  return (
    normalized.length >= 4 && utf8ByteLength(normalized) <= 253 && DOMAIN_HOST_RE.test(normalized)
  );
}

const domainFormSchema = z.object({
  host: z
    .string()
    .refine((v) => v.trim().length > 0, '请输入需要绑定的自定义品牌域名')
    .refine(
      (v) => isValidDomainHost(v),
      '请输入合法域名（如 go.acme.com，不含 http://、端口或路径）',
    ),
});

type DomainFormValues = z.infer<typeof domainFormSchema>;

interface DomainFormDialogProps {
  orgId: number;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated: (created: CustomDomain) => void;
}

export function DomainFormDialog({ orgId, open, onOpenChange, onCreated }: DomainFormDialogProps) {
  const [formError, setFormError] = useState<FormError | null>(null);
  const [confirmDiscard, setConfirmDiscard] = useState(false);

  const createDomain = useCreateDomain(orgId);
  const idem = useDraftIdempotencyKey();

  const {
    register,
    setError,
    handleSubmit,
    formState: { errors, isDirty },
  } = useForm<DomainFormValues>({
    resolver: zodResolver(domainFormSchema),
    defaultValues: { host: '' },
  });

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && createDomain.isPending) return;
    if (!nextOpen && isDirty) {
      setConfirmDiscard(true);
      return;
    }
    onOpenChange(nextOpen);
  }

  async function onValidSubmit(values: DomainFormValues) {
    const normalizedHost = values.host.trim().toLowerCase().replace(/\.+$/, '');
    setFormError(null);
    try {
      const created = await createDomain.mutateAsync({
        host: normalizedHost,
        idempotencyKey: idem.getKey(normalizedHost),
      });
      idem.reset();
      toast.success(`已添加域名 ${created.host}，请按指引完成 DNS TXT 所有权验证`);
      onCreated(created);
      onOpenChange(false);
    } catch (err) {
      setFormError(applyServerFieldError(err, setError, ['host']));
    }
  }

  return (
    <>
      <Dialog open={open} onOpenChange={handleOpenChange}>
        <DialogContent className="max-w-md">
          <DialogHeader>
            <DialogTitle>添加自定义域名</DialogTitle>
            <DialogDescription>
              绑定独立品牌域名后，需在 DNS 服务商添加一条 TXT 验证记录以签发按需 TLS 证书。
            </DialogDescription>
          </DialogHeader>

          <form className="space-y-4" onSubmit={handleSubmit(onValidSubmit)} noValidate>
            <div className="space-y-2">
              <Label htmlFor="domain-host">品牌域名</Label>
              <Input
                id="domain-host"
                type="text"
                required
                autoFocus
                placeholder="go.acme.com"
                className="font-mono"
                aria-invalid={Boolean(errors.host)}
                {...register('host', {
                  onChange: () => setFormError(null),
                })}
              />
              {errors.host?.message && (
                <p role="alert" className="text-xs font-medium text-stamp-red">
                  {errors.host.message}
                </p>
              )}
              <p className="text-xs text-muted-foreground">
                推荐填写子域名（如 go.example.com，便于 CNAME 接入）；根域名（如
                example.com）通常需配置 A 记录指向服务器 IP；暂不支持泛域名与 IP 地址。
              </p>
            </div>

            {formError && (
              <ErrorAlert compact message={formError.message} error={formError.error} />
            )}

            <DialogFooter>
              <Button
                type="button"
                variant="outline"
                disabled={createDomain.isPending}
                onClick={() => onOpenChange(false)}
              >
                取消
              </Button>
              <Button type="submit" variant="highlight" disabled={createDomain.isPending}>
                {createDomain.isPending ? '提交中…' : '添加域名'}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={confirmDiscard}
        onOpenChange={setConfirmDiscard}
        destructive={false}
        title="放弃未保存的域名输入？"
        description="关闭后已填写的域名将不会被保存。"
        confirmLabel="确认放弃"
        cancelLabel="继续填写"
        onConfirm={() => {
          setConfirmDiscard(false);
          onOpenChange(false);
        }}
      />
    </>
  );
}
