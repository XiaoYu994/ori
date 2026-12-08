import { type KeyboardEvent, useCallback, useState } from 'react';
import { zodResolver } from '@hookform/resolvers/zod';
import { useQueryClient } from '@tanstack/react-query';
import {
  AlertTriangle,
  Check,
  Loader2,
  Plus,
  RefreshCw,
  Sparkles,
  Tag as TagIcon,
} from 'lucide-react';
import { useForm, type UseFormSetError } from 'react-hook-form';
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
import { useDomainsEnabled, usePublicBaseUrl } from '@/features/auth/api';
import { useDomains } from '@/features/domains/api';
import { APIError } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { MAX_LINK_TITLE_BYTES, MAX_TAG_NAME_BYTES, MAX_TAGS_PER_LINK } from '@/lib/constants';
import {
  applyServerFieldError,
  type FormError,
  formErrorFrom,
  hasControlChars,
  utf8ByteLength,
} from '@/lib/form-helpers';
import { copyToClipboard } from '@/lib/format';
import { buildShortUrl, formatShortLabel, isValidCustomSlug } from '@/lib/short-url';
import { useDraftIdempotencyKey } from '@/lib/use-idempotency-key';
import {
  type AdminLink,
  fetchLinkDetail,
  linkCompositeKey,
  linkKeys,
  type TagColor,
  type UpdateLinkInput,
  useCreateLink,
  useCreateTag,
  useTags,
  useUpdateLink,
} from './api';
import { LinkCreatedView } from './LinkCreatedView';
import { LinkDomainSlugFields } from './LinkDomainSlugFields';
import { TAG_COLOR_META, TAG_COLOR_OPTIONS } from './tag-colors';
import { useLinkTitleFetch } from './useLinkTitleFetch';

function validLinkHTTPURL(raw: string): boolean {
  try {
    const parsed = new URL(raw);
    return (
      (parsed.protocol === 'http:' || parsed.protocol === 'https:') && utf8ByteLength(raw) <= 2048
    );
  } catch {
    return false;
  }
}

const linkFormSchema = z.object({
  url: z
    .string()
    .refine(
      (v) => v.trim().length > 0 && validLinkHTTPURL(v.trim()),
      '请输入有效的 http 或 https 目标地址',
    ),
  code: z
    .string()
    .refine(
      (v) => !v.trim() || isValidCustomSlug(v.trim()),
      '自定义短码须为 3～64 位字母/数字，首尾不能为连字符或下划线，且不能使用保留词',
    ),
  title: z
    .string()
    .refine((v) => !hasControlChars(v.trim()), '标题不能包含控制字符')
    .refine(
      (v) => utf8ByteLength(v.trim()) <= MAX_LINK_TITLE_BYTES,
      `标题长度不能超过 ${MAX_LINK_TITLE_BYTES} 字节`,
    ),
  tag_ids: z
    .array(z.number().int().positive())
    .max(MAX_TAGS_PER_LINK, `单条短链最多关联 ${MAX_TAGS_PER_LINK} 个标签`),
});

type LinkFormValues = z.infer<typeof linkFormSchema>;

function sameTagSelection(a: number[], b: number[]): boolean {
  if (a.length !== b.length) return false;
  const sa = [...a].sort((x, y) => x - y);
  const sb = [...b].sort((x, y) => x - y);
  return sa.every((v, idx) => v === sb[idx]);
}

function sameExpiration(a: ExpirationSelection, b: ExpirationSelection): boolean {
  return (
    a.kind === b.kind &&
    a.presetHours === b.presetHours &&
    a.iso === b.iso &&
    a.customLocal === b.customLocal
  );
}

interface LinkFormDialogProps {
  orgId: number;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  editingLink?: AdminLink | null;
  effectiveDomainId?: number;
  initialUrl?: string;
}

function needsHttpsPrefix(raw: string): boolean {
  const trimmed = raw.trim();
  if (!trimmed || /^https?:\/\//i.test(trimmed)) return false;
  return /^[^\s/]+\.[^\s]+/.test(trimmed);
}

/*
  用 key 挂载内部表单（而不是在 useEffect 里 setState 同步 props），
  保证每次打开弹窗都有干净初始值。新建成功后直接切换到「生成成功态」，
  让用户零跳转完成复制短链与保存二维码。
*/
export function LinkFormDialog({
  orgId,
  open,
  onOpenChange,
  editingLink,
  effectiveDomainId,
  initialUrl,
}: LinkFormDialogProps) {
  const createLink = useCreateLink(orgId);
  const updateLink = useUpdateLink(orgId);
  const isPending = createLink.isPending || updateLink.isPending;
  const [hasUnsaved, setHasUnsaved] = useState(false);
  const [confirmDiscard, setConfirmDiscard] = useState(false);

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && isPending) return;
    if (!nextOpen && hasUnsaved) {
      setConfirmDiscard(true);
      return;
    }
    if (!nextOpen) {
      setHasUnsaved(false);
    }
    onOpenChange(nextOpen);
  }

  return (
    <>
      <Dialog open={open} onOpenChange={handleOpenChange}>
        <DialogContent>
          {open && (
            <LinkFormInner
              key={
                editingLink
                  ? `edit-${linkCompositeKey(editingLink.code, editingLink.domain_id)}`
                  : `create-${initialUrl ?? ''}`
              }
              orgId={orgId}
              editingLink={editingLink ?? null}
              effectiveDomainId={effectiveDomainId}
              initialUrl={initialUrl}
              createLink={createLink}
              updateLink={updateLink}
              isPending={isPending}
              onDirtyChange={setHasUnsaved}
              onCancel={() => handleOpenChange(false)}
              onClose={() => {
                setHasUnsaved(false);
                setConfirmDiscard(false);
                onOpenChange(false);
              }}
            />
          )}
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={confirmDiscard}
        onOpenChange={setConfirmDiscard}
        destructive={false}
        title="放弃未保存的更改？"
        description="当前短链表单包含尚未保存的修改，关闭后输入将会丢失。"
        confirmLabel="确认放弃"
        cancelLabel="继续编辑"
        onConfirm={() => {
          setConfirmDiscard(false);
          setHasUnsaved(false);
          onOpenChange(false);
        }}
      />
    </>
  );
}

interface LinkFormInnerProps {
  orgId: number;
  editingLink: AdminLink | null;
  effectiveDomainId?: number;
  initialUrl?: string;
  createLink: ReturnType<typeof useCreateLink>;
  updateLink: ReturnType<typeof useUpdateLink>;
  isPending: boolean;
  onDirtyChange: (dirty: boolean) => void;
  onCancel: () => void;
  onClose: () => void;
}

interface ConflictDraft {
  url: string;
  title: string;
  expiration: ExpirationSelection;
  tagIds: number[];
}

type BuiltEditPayload =
  { ok: true; payload: UpdateLinkInput } | { ok: false; reason: 'invalid' | 'unchanged' };

function buildValidatedEditPayload(
  draft: ConflictDraft,
  referenceLink: AdminLink,
  setError: UseFormSetError<LinkFormValues>,
  setExpiresAtError: (msg: string | null) => void,
): BuiltEditPayload {
  const trimmedUrl = draft.url.trim();
  if (!trimmedUrl || !validLinkHTTPURL(trimmedUrl)) {
    setError('url', { type: 'manual', message: '请输入有效的 http 或 https 目标地址' });
    return { ok: false, reason: 'invalid' };
  }
  const trimmedTitle = draft.title.trim();
  if (hasControlChars(trimmedTitle)) {
    setError('title', { type: 'manual', message: '标题不能包含控制字符' });
    return { ok: false, reason: 'invalid' };
  }
  if (utf8ByteLength(trimmedTitle) > MAX_LINK_TITLE_BYTES) {
    setError('title', {
      type: 'manual',
      message: `标题长度不能超过 ${MAX_LINK_TITLE_BYTES} 字节`,
    });
    return { ok: false, reason: 'invalid' };
  }
  const expResult = resolveExpiration(draft.expiration, referenceLink.expires_at);
  if (expResult.action === 'error') {
    setExpiresAtError(expResult.message);
    return { ok: false, reason: 'invalid' };
  }
  setExpiresAtError(null);
  const payload: UpdateLinkInput = {};
  if (trimmedUrl !== referenceLink.url) {
    payload.url = trimmedUrl;
  }
  if (trimmedTitle !== (referenceLink.title ?? '')) {
    payload.title = trimmedTitle;
  }
  if (expResult.action === 'clear') {
    payload.expires_at = null;
  } else if (expResult.action === 'set') {
    payload.expires_at = expResult.iso;
  }
  const referenceTagIds = (referenceLink.tags ?? []).map((t) => t.id);
  if (!sameTagSelection(draft.tagIds, referenceTagIds)) {
    payload.tag_ids = draft.tagIds;
  }
  if (
    payload.url === undefined &&
    payload.title === undefined &&
    payload.expires_at === undefined &&
    payload.tag_ids === undefined
  ) {
    return { ok: false, reason: 'unchanged' };
  }
  if (typeof referenceLink.version === 'number' && referenceLink.version > 0) {
    payload.expected_version = referenceLink.version;
  }
  return { ok: true, payload };
}

function LinkFormInner({
  orgId,
  editingLink,
  effectiveDomainId,
  initialUrl,
  createLink,
  updateLink,
  isPending,
  onDirtyChange,
  onCancel,
  onClose,
}: LinkFormInnerProps) {
  const isEdit = editingLink !== null;
  const publicBaseUrl = usePublicBaseUrl();
  const domainsEnabled = useDomainsEnabled();
  const queryClient = useQueryClient();
  const tagsQuery = useTags(orgId);
  const domainsQuery = useDomains(orgId, !isEdit && domainsEnabled);
  const verifiedDomains = (domainsQuery.data ?? []).filter((d) => d.status === 'verified');
  const createTag = useCreateTag(orgId);
  const availableTags = tagsQuery.data ?? [];

  const [selectedDomainId, setSelectedDomainId] = useState<number | undefined>(undefined);
  const linkIdem = useDraftIdempotencyKey();
  const quickTagIdem = useDraftIdempotencyKey();

  const [baseLink, setBaseLink] = useState<AdminLink | null>(editingLink);
  const [initialExpiration, setInitialExpiration] = useState<ExpirationSelection>(() =>
    createInitialExpiration(isEdit ? 'edit' : 'create', editingLink?.expires_at),
  );
  const [expiration, setExpiration] = useState<ExpirationSelection>(() =>
    createInitialExpiration(isEdit ? 'edit' : 'create', editingLink?.expires_at),
  );
  const [expiresAtError, setExpiresAtError] = useState<string | null>(null);

  const [quickTagOpen, setQuickTagOpen] = useState(false);
  const [quickTagName, setQuickTagName] = useState('');
  const [quickTagColor, setQuickTagColor] = useState<TagColor>('yellow');
  const [quickTagError, setQuickTagError] = useState<FormError | null>(null);

  const [formError, setFormError] = useState<FormError | null>(null);
  const [conflictDraft, setConflictDraft] = useState<ConflictDraft | null>(null);
  const [conflictRefreshed, setConflictRefreshed] = useState(false);
  const [pullingLatest, setPullingLatest] = useState(false);
  const [createdLink, setCreatedLink] = useState<AdminLink | null>(null);

  const {
    register,
    watch,
    setValue,
    setError,
    reset,
    handleSubmit,
    formState: { errors, isDirty },
  } = useForm<LinkFormValues>({
    resolver: zodResolver(linkFormSchema),
    defaultValues: {
      url: editingLink?.url ?? initialUrl ?? '',
      code: '',
      title: editingLink?.title ?? '',
      tag_ids: (editingLink?.tags ?? []).map((t) => t.id),
    },
  });

  const url = watch('url');
  const selectedTagIds = watch('tag_ids');

  const updateDirtyFlag = useCallback(
    (nextFormDirty: boolean, nextExp: ExpirationSelection, nextCreated = createdLink) => {
      if (nextCreated) {
        onDirtyChange(false);
        return;
      }
      onDirtyChange(nextFormDirty || !sameExpiration(nextExp, initialExpiration));
    },
    [createdLink, initialExpiration, onDirtyChange],
  );

  const handleApplyFetchedTitle = useCallback(
    (fetchedTitle: string, markDirty: boolean) => {
      setValue('title', fetchedTitle, { shouldDirty: markDirty, shouldValidate: true });
      if (markDirty) {
        updateDirtyFlag(true, expiration);
      }
    },
    [expiration, setValue, updateDirtyFlag],
  );

  const {
    fetchingTitle,
    scheduleTitleFetch,
    markManualTitleEdit,
    triggerManualFetch,
    cancelPendingTitleFetch,
    resetTitleFetchState,
  } = useLinkTitleFetch({
    orgId,
    enabled: !isEdit && !createdLink,
    isValidURL: validLinkHTTPURL,
    onApplyTitle: handleApplyFetchedTitle,
  });

  function toggleTag(tagId: number) {
    setFormError(null);
    if (selectedTagIds.includes(tagId)) {
      const next = selectedTagIds.filter((id) => id !== tagId);
      setValue('tag_ids', next, { shouldDirty: true, shouldValidate: true });
      updateDirtyFlag(true, expiration);
      return;
    }
    if (selectedTagIds.length >= MAX_TAGS_PER_LINK) {
      setError('tag_ids', {
        type: 'manual',
        message: `单条短链最多关联 ${MAX_TAGS_PER_LINK} 个标签`,
      });
      return;
    }
    const next = [...selectedTagIds, tagId];
    setValue('tag_ids', next, { shouldDirty: true, shouldValidate: true });
    updateDirtyFlag(true, expiration);
  }

  async function handleQuickCreateTag() {
    const trimmed = quickTagName.trim();
    if (!trimmed) {
      setQuickTagError({ message: '标签名称不能为空' });
      return;
    }
    if (hasControlChars(trimmed)) {
      setQuickTagError({ message: '标签名称不能包含控制字符' });
      return;
    }
    if (utf8ByteLength(trimmed) > MAX_TAG_NAME_BYTES) {
      setQuickTagError({ message: `标签名称长度不能超过 ${MAX_TAG_NAME_BYTES} 字节` });
      return;
    }
    setQuickTagError(null);
    try {
      const created = await createTag.mutateAsync({
        name: trimmed,
        color: quickTagColor,
        idempotencyKey: quickTagIdem.getKey(`${trimmed}:${quickTagColor}`),
      });
      quickTagIdem.reset();
      setQuickTagName('');
      setQuickTagOpen(false);
      if (!selectedTagIds.includes(created.id) && selectedTagIds.length < MAX_TAGS_PER_LINK) {
        const nextTags = [...selectedTagIds, created.id];
        setValue('tag_ids', nextTags, { shouldDirty: true, shouldValidate: true });
        updateDirtyFlag(true, expiration);
      }
      toast.success(`已新建并选中标签 #${created.name}`);
    } catch (err) {
      setQuickTagError(formErrorFrom(err));
    }
  }

  function handleQuickTagKeyDown(e: KeyboardEvent<HTMLInputElement>) {
    if (e.key === 'Enter') {
      e.preventDefault();
      e.stopPropagation();
      void handleQuickCreateTag();
    }
  }

  // 编辑、拉取最新与覆盖提交始终传显式 domain_id（默认域名传 0），防止跨域名同短码触发 409 歧义错误。
  function resolveEditDomainId(target: AdminLink): number {
    return target.domain_id ?? effectiveDomainId ?? 0;
  }

  async function submitUpdate(
    code: string,
    domainId: number,
    payload: UpdateLinkInput,
    draft: ConflictDraft,
  ) {
    setFormError(null);
    try {
      await updateLink.mutateAsync({ code, domainId, payload });
      toast.success(`已更新短链 ${formatShortLabel(code, undefined, baseLink?.domain_host)}`);
      onClose();
    } catch (err) {
      if (
        err instanceof APIError &&
        (err.code === 'LINK_VERSION_CONFLICT' || (err.status === 409 && !err.code))
      ) {
        setConflictDraft(draft);
        setConflictRefreshed(false);
        setFormError(formErrorFrom(err));
        return;
      }
      if (err instanceof APIError && err.field === 'expires_at') {
        setExpiresAtError(err.message);
        return;
      }
      setFormError(applyServerFieldError(err, setError, ['url', 'title', 'tag_ids']));
    }
  }

  async function onValidSubmit(values: LinkFormValues) {
    cancelPendingTitleFetch();
    const trimmedUrl = values.url.trim();
    const trimmedCode = values.code.trim();
    const trimmedTitle = values.title.trim();

    if (isEdit && baseLink) {
      const draft: ConflictDraft = {
        url: trimmedUrl,
        title: trimmedTitle,
        expiration,
        tagIds: values.tag_ids,
      };
      const built = buildValidatedEditPayload(draft, baseLink, setError, setExpiresAtError);
      if (!built.ok) {
        if (built.reason === 'unchanged') {
          setFormError({ message: '当前表单内容未发生变更，无需保存' });
        }
        return;
      }
      await submitUpdate(baseLink.code, resolveEditDomainId(baseLink), built.payload, draft);
      return;
    }

    const expResult = resolveExpiration(expiration);
    if (expResult.action === 'error') {
      setExpiresAtError(expResult.message);
      return;
    }
    setExpiresAtError(null);
    setFormError(null);

    const reqBody = {
      url: trimmedUrl,
      ...(trimmedCode ? { code: trimmedCode } : {}),
      ...(selectedDomainId !== undefined ? { domain_id: selectedDomainId } : {}),
      ...(trimmedTitle ? { title: trimmedTitle } : {}),
      ...(expResult.action === 'set' ? { expires_at: expResult.iso } : {}),
      ...(values.tag_ids.length > 0 ? { tag_ids: values.tag_ids } : {}),
    };

    try {
      const created = await createLink.mutateAsync({
        ...reqBody,
        idempotencyKey: linkIdem.getKey(JSON.stringify(reqBody)),
      });
      linkIdem.reset();
      const shortUrl = buildShortUrl(created.code, publicBaseUrl, created.domain_host);
      const shortLabel = formatShortLabel(created.code, undefined, created.domain_host);
      const copied = await copyToClipboard(shortUrl);
      toast.success(copied ? `已生成并复制 ${shortLabel}` : `已生成短链 ${shortLabel}`);
      setCreatedLink(created);
      onDirtyChange(false);
    } catch (err) {
      if (err instanceof APIError && err.field === 'expires_at') {
        setExpiresAtError(err.message);
        return;
      }
      setFormError(applyServerFieldError(err, setError, ['url', 'title', 'tag_ids', 'code']));
    }
  }

  async function handlePullLatest() {
    if (!baseLink) return;
    setPullingLatest(true);
    setFormError(null);
    setExpiresAtError(null);
    try {
      const targetDomainId = resolveEditDomainId(baseLink);
      const latest = await fetchLinkDetail(orgId, baseLink.code, undefined, targetDomainId);
      queryClient.setQueryData(linkKeys.detail(orgId, baseLink.code, targetDomainId), latest);
      setBaseLink(latest);
      reset({
        url: latest.url,
        code: '',
        title: latest.title ?? '',
        tag_ids: (latest.tags ?? []).map((t) => t.id),
      });
      const nextInitExp = createInitialExpiration('edit', latest.expires_at);
      setInitialExpiration(nextInitExp);
      setExpiration(nextInitExp);
      onDirtyChange(false);
      setConflictRefreshed(true);
    } catch (err) {
      setFormError(formErrorFrom(err));
    } finally {
      setPullingLatest(false);
    }
  }

  async function handleOverwriteWithMine() {
    if (!baseLink || !conflictDraft) return;
    setPullingLatest(true);
    try {
      const targetDomainId = resolveEditDomainId(baseLink);
      const latest = conflictRefreshed
        ? baseLink
        : await fetchLinkDetail(orgId, baseLink.code, undefined, targetDomainId);
      const latestDomainId = resolveEditDomainId(latest);
      queryClient.setQueryData(linkKeys.detail(orgId, latest.code, latestDomainId), latest);
      setBaseLink(latest);
      const built = buildValidatedEditPayload(conflictDraft, latest, setError, setExpiresAtError);
      if (!built.ok) {
        if (built.reason === 'unchanged') {
          toast.info('内容已与服务端最新版本一致');
          onClose();
        }
        return;
      }
      await submitUpdate(latest.code, latestDomainId, built.payload, conflictDraft);
    } catch (err) {
      setFormError(formErrorFrom(err));
    } finally {
      setPullingLatest(false);
    }
  }

  function handleCreateAnother() {
    resetTitleFetchState();
    setCreatedLink(null);
    setSelectedDomainId(undefined);
    linkIdem.reset();
    reset({ url: '', code: '', title: '', tag_ids: [] });
    const resetExp = createInitialExpiration('create');
    setInitialExpiration(resetExp);
    setExpiration(resetExp);
    setExpiresAtError(null);
    setFormError(null);
    onDirtyChange(false);
  }

  if (createdLink) {
    return (
      <LinkCreatedView
        createdLink={createdLink}
        publicBaseUrl={publicBaseUrl}
        onCreateAnother={handleCreateAnother}
        onClose={onClose}
      />
    );
  }

  const showHttpsHint = needsHttpsPrefix(url);
  const busy = isPending || pullingLatest || createTag.isPending;

  return (
    <>
      <DialogHeader>
        <DialogTitle>
          {isEdit && baseLink
            ? `编辑短链 ${formatShortLabel(baseLink.code, undefined, baseLink.domain_host)}`
            : '创建短链'}
        </DialogTitle>
        <DialogDescription className={isEdit ? undefined : 'sr-only'}>
          {isEdit && baseLink
            ? '保存后新网址立即生效，系统将自动复检安全性。'
            : '填写目标网址、可选标题、标签与有效期。'}
        </DialogDescription>
      </DialogHeader>

      <form className="space-y-4" onSubmit={handleSubmit(onValidSubmit)} noValidate>
        <div className="space-y-2">
          <Label htmlFor="link-url">目标网址</Label>
          <Input
            id="link-url"
            type="url"
            required
            autoFocus
            placeholder="https://example.com/landing?ref=ori"
            aria-invalid={Boolean(errors.url)}
            {...register('url', {
              onChange: (e: React.ChangeEvent<HTMLInputElement>) => {
                setFormError(null);
                updateDirtyFlag(true, expiration);
                scheduleTitleFetch(e.target.value);
              },
            })}
          />
          {errors.url?.message && (
            <p role="alert" className="text-xs font-medium text-stamp-red">
              {errors.url.message}
            </p>
          )}
          {showHttpsHint && (
            <div className="flex items-center justify-between gap-2 rounded-lg border border-ink/30 bg-hl-yellow/35 px-2.5 py-1.5 text-xs text-ink">
              <span>检测到未带协议头，需要补全为 https:// 吗？</span>
              <button
                type="button"
                onClick={() => {
                  const completed = `https://${url.trim()}`;
                  setValue('url', completed, {
                    shouldDirty: true,
                    shouldValidate: true,
                  });
                  updateDirtyFlag(true, expiration);
                  scheduleTitleFetch(completed);
                }}
                className="inline-flex shrink-0 items-center gap-1 rounded-md border border-ink bg-card px-2 py-0.5 font-medium hover:bg-hl-yellow cursor-pointer"
              >
                <Sparkles className="size-3" />
                补全协议
              </button>
            </div>
          )}
        </div>

        {!isEdit && (
          <LinkDomainSlugFields
            verifiedDomains={verifiedDomains}
            selectedDomainId={selectedDomainId}
            onDomainChange={(nextId) => {
              setSelectedDomainId(nextId);
              setFormError(null);
            }}
            publicBaseUrl={publicBaseUrl}
            slugInputProps={register('code', {
              onChange: () => {
                setFormError(null);
                updateDirtyFlag(true, expiration);
              },
            })}
            slugError={errors.code?.message}
            disabled={busy}
          />
        )}

        <div className="space-y-2">
          <div className="flex items-center justify-between gap-2">
            <Label htmlFor="link-title">标题 / 备注（可选）</Label>
            {!isEdit && (
              <div className="flex items-center gap-2">
                {fetchingTitle && (
                  <span className="inline-flex items-center gap-1 text-xs text-ink-secondary">
                    <Loader2 className="size-3 animate-spin" />
                    获取标题中…
                  </span>
                )}
                <button
                  type="button"
                  aria-label="自动获取网页标题"
                  disabled={!validLinkHTTPURL(url.trim()) || fetchingTitle || busy}
                  onClick={() => triggerManualFetch(url)}
                  className="inline-flex cursor-pointer items-center gap-1 rounded-md px-1.5 py-0.5 text-xs font-medium text-ink-secondary hover:bg-paper-warm hover:text-ink disabled:cursor-not-allowed disabled:opacity-45"
                >
                  <RefreshCw className={cn('size-3', fetchingTitle && 'animate-spin')} />
                  获取标题
                </button>
              </div>
            )}
          </div>
          <Input
            id="link-title"
            type="text"
            placeholder="例如：2026 春季发布会主落地页"
            aria-invalid={Boolean(errors.title)}
            {...register('title', {
              onChange: () => {
                markManualTitleEdit();
                setFormError(null);
                updateDirtyFlag(true, expiration);
              },
            })}
          />
          {errors.title?.message && (
            <p role="alert" className="text-xs font-medium text-stamp-red">
              {errors.title.message}
            </p>
          )}
        </div>

        <div className="space-y-2">
          <div className="flex items-center justify-between gap-2">
            <Label className="inline-flex items-center gap-1.5">
              <TagIcon className="size-3.5 text-ink-secondary" />
              标签分类（可选，{selectedTagIds.length}/{MAX_TAGS_PER_LINK}）
            </Label>
            <button
              type="button"
              onClick={() => {
                setQuickTagOpen((prev) => !prev);
                setQuickTagError(null);
              }}
              className="inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 text-xs font-medium text-ink-secondary hover:bg-paper-warm hover:text-ink cursor-pointer"
            >
              <Plus className="size-3" />
              {quickTagOpen ? '收起新建' : '新建标签'}
            </button>
          </div>

          {availableTags.length > 0 ? (
            <div className="flex flex-wrap gap-1.5" role="group" aria-label="选择短链标签">
              {availableTags.map((tag) => {
                const selected = selectedTagIds.includes(tag.id);
                const disabled = !selected && selectedTagIds.length >= MAX_TAGS_PER_LINK;
                const meta = TAG_COLOR_META[tag.color] ?? TAG_COLOR_META.slate;
                return (
                  <button
                    key={tag.id}
                    type="button"
                    aria-pressed={selected}
                    disabled={disabled}
                    onClick={() => toggleTag(tag.id)}
                    className={cn(
                      'inline-flex items-center gap-1 rounded-md border px-2 py-1 text-xs font-medium transition-all',
                      meta.badgeClass,
                      selected && 'border-ink ring-2 ring-ink font-bold',
                      disabled
                        ? 'opacity-45 cursor-not-allowed'
                        : 'cursor-pointer hover:border-ink',
                    )}
                  >
                    {selected && <Check className="size-3" />}
                    <span>#{tag.name}</span>
                  </button>
                );
              })}
            </div>
          ) : (
            <p className="text-xs text-muted-foreground">
              暂无可用标签，可点击右侧「新建标签」快速创建。
            </p>
          )}
          {errors.tag_ids?.message && (
            <p role="alert" className="text-xs font-medium text-stamp-red">
              {errors.tag_ids.message}
            </p>
          )}

          {quickTagOpen && (
            <div className="space-y-2 rounded-xl border border-dashed border-ink/50 bg-paper-warm/60 p-2.5">
              <div className="flex items-center gap-2">
                <Input
                  aria-label="快捷新建标签名称"
                  value={quickTagName}
                  onChange={(e) => {
                    setQuickTagName(e.target.value);
                    setQuickTagError(null);
                  }}
                  onKeyDown={handleQuickTagKeyDown}
                  placeholder="输入标签名，如：大促活动"
                  className="h-7 flex-1 text-xs"
                />
                <Button
                  type="button"
                  size="sm"
                  variant="highlight"
                  disabled={createTag.isPending}
                  onClick={() => void handleQuickCreateTag()}
                  className="h-7 px-2.5 text-xs"
                >
                  添加并选中
                </Button>
              </div>
              <div className="flex flex-wrap items-center gap-1.5">
                {TAG_COLOR_OPTIONS.map((color) => {
                  const meta = TAG_COLOR_META[color];
                  const selected = quickTagColor === color;
                  return (
                    <button
                      key={color}
                      type="button"
                      aria-label={`快捷标签颜色 ${meta.label}`}
                      aria-pressed={selected}
                      onClick={() => setQuickTagColor(color)}
                      className={cn(
                        'inline-flex size-5 items-center justify-center rounded-full border cursor-pointer',
                        meta.swatchClass,
                        selected ? 'border-ink ring-2 ring-ink' : 'border-ink/40',
                      )}
                    >
                      {selected && <Check className="size-2.5 text-ink" />}
                    </button>
                  );
                })}
              </div>
              {quickTagError && (
                <ErrorAlert compact message={quickTagError.message} error={quickTagError.error} />
              )}
            </div>
          )}
        </div>

        <div className="space-y-1.5">
          <ExpirationPicker
            id="link-expires"
            mode={isEdit ? 'edit' : 'create'}
            initialIso={baseLink?.expires_at}
            value={expiration}
            onChange={(next) => {
              setExpiration(next);
              setExpiresAtError(null);
              updateDirtyFlag(isDirty, next);
            }}
          />
          {expiresAtError && (
            <p role="alert" className="text-xs font-medium text-stamp-red">
              {expiresAtError}
            </p>
          )}
        </div>

        {conflictDraft && (
          <div className="space-y-2.5 rounded-xl border-[1.25px] border-stamp-red/70 bg-red-50/75 p-3 text-xs text-[#991b1b]">
            <div className="flex items-start gap-2">
              <AlertTriangle className="mt-0.5 size-4 shrink-0" />
              <div className="space-y-1">
                <p className="font-bold">检测到并发修改冲突（版本已过期）</p>
                <p>
                  {conflictRefreshed && baseLink
                    ? `已同步服务端最新版本 v${baseLink.version ?? 1}（目标：${baseLink.url}）。你可以微调当前表单后点击「保存修改」，或直接用先前的修改覆盖。`
                    : '其他成员刚刚更新了这条短链，请先拉取最新内容确认变化，或强制用你的修改覆盖。'}
                </p>
              </div>
            </div>
            <div className="flex flex-wrap items-center gap-2 pl-6">
              <Button
                type="button"
                size="sm"
                variant="outline"
                disabled={busy}
                onClick={() => void handlePullLatest()}
                className="h-7 bg-card px-2.5 text-xs text-ink"
              >
                <RefreshCw className="size-3" />
                拉取最新内容
              </Button>
              <Button
                type="button"
                size="sm"
                variant="destructive"
                disabled={busy}
                onClick={() => void handleOverwriteWithMine()}
                className="h-7 px-2.5 text-xs"
              >
                用我的修改覆盖
              </Button>
            </div>
          </div>
        )}

        {formError && <ErrorAlert compact message={formError.message} error={formError.error} />}

        <DialogFooter>
          <Button type="button" variant="outline" disabled={busy} onClick={onCancel}>
            取消
          </Button>
          <Button type="submit" variant="highlight" disabled={busy}>
            {isPending ? '保存中…' : isEdit ? '保存修改' : '生成短链'}
          </Button>
        </DialogFooter>
      </form>
    </>
  );
}
