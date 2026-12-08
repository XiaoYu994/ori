import { useState } from 'react';
import { zodResolver } from '@hookform/resolvers/zod';
import { Terminal } from 'lucide-react';
import { useForm } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { CopyButton } from '@/components/CopyButton';
import { ErrorAlert } from '@/components/ErrorAlert';
import {
  createInitialExpiration,
  type ExpirationSelection,
  resolveExpiration,
} from '@/components/expiration-helpers';
import { ExpirationPicker } from '@/components/ExpirationPicker';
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
import { Switch } from '@/components/ui/switch';
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { useMCPEnabled } from '@/features/auth/api';
import { APIError } from '@/lib/api-client';
import { MAX_API_KEY_NAME_BYTES } from '@/lib/constants';
import { ENDPOINTS } from '@/lib/endpoints';
import {
  applyServerFieldError,
  type FormError,
  hasControlChars,
  utf8ByteLength,
} from '@/lib/form-helpers';
import { ALL_API_KEY_SCOPES, type APIKeyScope, type IssuedAPIKey, useIssueAPIKey } from './api';
import { buildRemoteMCPConfig } from './MCPSetupCard';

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

function buildCurlExample(scopes: APIKeyScope[], tokenExpr: string): string {
  const origin = window.location.origin;
  if (scopes.includes('links:write')) {
    return `curl -sS -X POST ${origin}${ENDPOINTS.links.listCreate} \\\n  -H 'Authorization: Bearer ${tokenExpr}' \\\n  -H 'Content-Type: application/json' \\\n  -d '{"url":"https://example.com"}'`;
  }
  if (scopes.includes('links:read')) {
    return `curl -sS '${origin}${ENDPOINTS.links.listCreate}?limit=10' \\\n  -H 'Authorization: Bearer ${tokenExpr}'`;
  }
  return `curl -sS '${origin}${ENDPOINTS.links.stats('<短码>')}' \\\n  -H 'Authorization: Bearer ${tokenExpr}'`;
}

interface IssueAPIKeyDialogProps {
  orgId: number;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onIssued?: (issued: IssuedAPIKey) => void;
}

export function IssueAPIKeyDialog({ orgId, open, onOpenChange, onIssued }: IssueAPIKeyDialogProps) {
  const [expiration, setExpiration] = useState<ExpirationSelection>(() =>
    createInitialExpiration('create'),
  );
  const [expiresAtError, setExpiresAtError] = useState<string | null>(null);
  const [formError, setFormError] = useState<FormError | null>(null);
  const [confirmDiscard, setConfirmDiscard] = useState(false);

  const [issuedKey, setIssuedKey] = useState<IssuedAPIKey | null>(null);
  const [secretCopied, setSecretCopied] = useState(false);
  const [pendingSecretAction, setPendingSecretAction] = useState<'close' | 'another' | null>(null);
  const [embedPlaintext, setEmbedPlaintext] = useState(false);
  const [snippetTab, setSnippetTab] = useState<'curl' | 'mcp'>('curl');

  const mcpEnabled = useMCPEnabled(open);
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

  function resetAll() {
    reset({ name: '', scopes: ['links:read'] });
    setExpiration(createInitialExpiration('create'));
    setExpiresAtError(null);
    setFormError(null);
    setConfirmDiscard(false);
    setIssuedKey(null);
    setSecretCopied(false);
    setPendingSecretAction(null);
    setEmbedPlaintext(false);
    setSnippetTab('curl');
  }

  function closeImmediately() {
    resetAll();
    onOpenChange(false);
  }

  function handleRequestSecretAction(action: 'close' | 'another') {
    if (!secretCopied) {
      setPendingSecretAction(action);
      return;
    }
    if (action === 'another') {
      resetAll();
      return;
    }
    closeImmediately();
  }

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && issueKey.isPending) return;
    if (!nextOpen) {
      if (issuedKey) {
        handleRequestSecretAction('close');
        return;
      }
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
      setIssuedKey(issued);
      setSecretCopied(false);
      setPendingSecretAction(null);
      setEmbedPlaintext(false);
      setSnippetTab('curl');
      onIssued?.(issued);
    } catch (err) {
      if (err instanceof APIError && err.field === 'expires_at') {
        setExpiresAtError(err.message);
        return;
      }
      setFormError(applyServerFieldError(err, setError, ['name', 'scopes']));
    }
  }

  const activeSnippetTab = mcpEnabled ? snippetTab : 'curl';
  const snippetTokenExpr = issuedKey && embedPlaintext ? issuedKey.api_key : '$ORI_API_KEY';
  const issuedSnippet = issuedKey
    ? activeSnippetTab === 'mcp'
      ? buildRemoteMCPConfig(window.location.origin, snippetTokenExpr)
      : buildCurlExample(issuedKey.scopes, snippetTokenExpr)
    : '';

  return (
    <>
      <Dialog open={open} onOpenChange={handleOpenChange}>
        <DialogContent
          className={issuedKey ? 'max-w-xl' : undefined}
          onInteractOutside={(e) => {
            if (issuedKey) e.preventDefault();
          }}
        >
          {issuedKey ? (
            <OneTimeSecretView
              key={issuedKey.api_key}
              title={
                issuedKey.name
                  ? `API Key「${issuedKey.name}」已创建`
                  : `API Key #${issuedKey.id} 已创建`
              }
              description="密钥明文仅在创建时完整展示一次，关闭后将无法再次查看，请妥善保存。"
              secret={issuedKey.api_key}
              secretTestId="issued-api-key-secret"
              copyLabel="复制密钥"
              copyToastMessage="已复制明文 API Key"
              copied={secretCopied}
              onCopied={() => setSecretCopied(true)}
              onRequestClose={() => handleRequestSecretAction('close')}
              secondaryAction={{
                label: '继续创建下一把',
                onClick: () => handleRequestSecretAction('another'),
              }}
            >
              <div className="overflow-hidden rounded-xl border-[1.25px] border-ink bg-ink text-primary-foreground">
                <div className="flex flex-wrap items-center justify-between gap-2 border-b border-white/15 px-3 py-2 text-xs text-white/80">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="inline-flex items-center gap-1.5 font-mono">
                      <Terminal className="size-3.5" />
                      {activeSnippetTab === 'mcp' ? '远程 MCP 配置' : '快速验证命令'}
                    </span>
                    {mcpEnabled && (
                      <Tabs
                        value={activeSnippetTab}
                        onValueChange={(next) => setSnippetTab(next as 'curl' | 'mcp')}
                      >
                        <TabsList
                          aria-label="示例片段类型"
                          className="h-auto gap-1 rounded-md border-0 bg-white/10 p-0.5"
                        >
                          <TabsTrigger
                            value="curl"
                            className="rounded px-2 py-0.5 text-xs text-white/80 hover:text-white data-[state=active]:bg-hl-yellow data-[state=active]:font-bold data-[state=active]:text-ink data-[state=active]:after:hidden"
                          >
                            cURL
                          </TabsTrigger>
                          <TabsTrigger
                            value="mcp"
                            className="rounded px-2 py-0.5 text-xs text-white/80 hover:text-white data-[state=active]:bg-hl-yellow data-[state=active]:font-bold data-[state=active]:text-ink data-[state=active]:after:hidden"
                          >
                            远程 MCP
                          </TabsTrigger>
                        </TabsList>
                      </Tabs>
                    )}
                  </div>
                  <div className="flex flex-wrap items-center gap-3">
                    <label
                      htmlFor="embed-plaintext-in-snippet"
                      className="inline-flex cursor-pointer select-none items-center gap-2 text-xs text-white/85"
                    >
                      <Switch
                        id="embed-plaintext-in-snippet"
                        checked={embedPlaintext}
                        onCheckedChange={setEmbedPlaintext}
                        className="border-white/50 data-[state=checked]:bg-hl-yellow data-[state=unchecked]:bg-white/20"
                      />
                      <span>在示例命令中填入本次明文</span>
                    </label>
                    <CopyButton
                      value={issuedSnippet}
                      variant="pill"
                      label={activeSnippetTab === 'mcp' ? '复制配置' : '复制命令'}
                      toastMessage={
                        activeSnippetTab === 'mcp' ? '已复制远程 MCP 配置' : '已复制示例命令'
                      }
                      fallbackMessage="剪贴板不可用，请从下方命令框手动复制"
                      onCopied={() => {
                        if (embedPlaintext) setSecretCopied(true);
                      }}
                      className="h-6 border-white/30 bg-white/10 text-white hover:bg-white/20 hover:text-white"
                    />
                  </div>
                </div>
                <pre
                  data-testid={
                    activeSnippetTab === 'mcp' ? 'issued-api-key-mcp' : 'issued-api-key-curl'
                  }
                  className="overflow-x-auto p-3 font-mono text-xs leading-relaxed text-amber-100"
                >
                  {issuedSnippet}
                </pre>
              </div>
            </OneTimeSecretView>
          ) : (
            <>
              <DialogHeader>
                <DialogTitle>创建组织 API{'\u00A0'}Key</DialogTitle>
                <DialogDescription>
                  仅用于调用短链与统计接口，无成员或密钥管理权限。
                </DialogDescription>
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
                        className="flex cursor-pointer items-start gap-2.5 text-sm"
                      >
                        <input
                          type="checkbox"
                          className="mt-0.5 size-4 rounded border-ink accent-ink"
                          checked={scopes.includes(item.value)}
                          onChange={() => toggleScope(item.value)}
                        />
                        <span>
                          <span className="font-mono text-xs font-bold text-ink">{item.title}</span>
                          <span className="block text-xs text-ink-secondary">
                            {item.description}
                          </span>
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
            </>
          )}
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={confirmDiscard}
        onOpenChange={setConfirmDiscard}
        destructive={false}
        title="放弃未保存的更改？"
        description="API Key 配置尚未提交，关闭后已填写内容将会丢失。"
        confirmLabel="确认放弃"
        cancelLabel="继续编辑"
        onConfirm={closeImmediately}
      />

      <OneTimeSecretLeaveConfirm
        open={pendingSecretAction !== null}
        onOpenChange={(nextOpen) => {
          if (!nextOpen) setPendingSecretAction(null);
        }}
        confirmLabel={pendingSecretAction === 'another' ? '继续创建' : '确认关闭'}
        onConfirm={() => {
          const action = pendingSecretAction;
          if (action === 'another') {
            resetAll();
          } else {
            closeImmediately();
          }
        }}
      />
    </>
  );
}
