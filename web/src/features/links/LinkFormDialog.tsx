import { type FormEvent, type KeyboardEvent, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  AlertTriangle,
  Check,
  ExternalLink,
  Plus,
  RefreshCw,
  Sparkles,
  Tag as TagIcon,
} from 'lucide-react';
import { toast } from 'sonner';
import { CopyButton } from '@/components/CopyButton';
import { CourierCat } from '@/components/CourierCat';
import { ErrorAlert } from '@/components/ErrorAlert';
import {
  createInitialExpiration,
  type ExpirationSelection,
  resolveExpiration,
} from '@/components/expiration-helpers';
import { ExpirationPicker } from '@/components/ExpirationPicker';
import { QRCodeCard } from '@/components/QRCodeCard';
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
import { usePublicBaseUrl } from '@/features/auth/api';
import { APIError, getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { MAX_LINK_TITLE_BYTES, MAX_TAG_NAME_BYTES, MAX_TAGS_PER_LINK } from '@/lib/constants';
import { appendQRMarker, buildShortUrl } from '@/lib/short-url';
import {
  type AdminLink,
  fetchLinkDetail,
  linkKeys,
  type TagColor,
  type UpdateLinkInput,
  useCreateLink,
  useCreateTag,
  useTags,
  useUpdateLink,
} from './api';
import { TAG_COLOR_META, TAG_COLOR_OPTIONS } from './tag-colors';
import { TagBadge } from './TagBadge';

const utf8Encoder = new TextEncoder();

function hasControlChar(raw: string): boolean {
  for (let i = 0; i < raw.length; i += 1) {
    const code = raw.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return true;
  }
  return false;
}

function sameTagSelection(a: number[], b: number[]): boolean {
  if (a.length !== b.length) return false;
  const sa = [...a].sort((x, y) => x - y);
  const sb = [...b].sort((x, y) => x - y);
  return sa.every((v, idx) => v === sb[idx]);
}

interface LinkFormDialogProps {
  orgId: number;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  editingLink?: AdminLink | null;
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
export function LinkFormDialog({ orgId, open, onOpenChange, editingLink }: LinkFormDialogProps) {
  const createLink = useCreateLink(orgId);
  const updateLink = useUpdateLink(orgId);
  const isPending = createLink.isPending || updateLink.isPending;

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && isPending) return;
    onOpenChange(nextOpen);
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent>
        {open && (
          <LinkFormInner
            key={editingLink ? `edit-${editingLink.code}` : 'create-new'}
            orgId={orgId}
            editingLink={editingLink ?? null}
            createLink={createLink}
            updateLink={updateLink}
            isPending={isPending}
            onCancel={() => handleOpenChange(false)}
            onClose={() => onOpenChange(false)}
          />
        )}
      </DialogContent>
    </Dialog>
  );
}

interface LinkFormInnerProps {
  orgId: number;
  editingLink: AdminLink | null;
  createLink: ReturnType<typeof useCreateLink>;
  updateLink: ReturnType<typeof useUpdateLink>;
  isPending: boolean;
  onCancel: () => void;
  onClose: () => void;
}

interface ConflictDraft {
  url: string;
  title: string;
  expiration: ExpirationSelection;
  tagIds: number[];
}

function LinkFormInner({
  orgId,
  editingLink,
  createLink,
  updateLink,
  isPending,
  onCancel,
  onClose,
}: LinkFormInnerProps) {
  const isEdit = editingLink !== null;
  const publicBaseUrl = usePublicBaseUrl();
  const queryClient = useQueryClient();
  const tagsQuery = useTags(orgId);
  const createTag = useCreateTag(orgId);
  const availableTags = tagsQuery.data ?? [];

  const [baseLink, setBaseLink] = useState<AdminLink | null>(editingLink);
  const [url, setUrl] = useState(editingLink?.url ?? '');
  const [title, setTitle] = useState(editingLink?.title ?? '');
  const [selectedTagIds, setSelectedTagIds] = useState<number[]>(() =>
    (editingLink?.tags ?? []).map((t) => t.id),
  );
  const [expiration, setExpiration] = useState<ExpirationSelection>(() =>
    createInitialExpiration(isEdit ? 'edit' : 'create', editingLink?.expires_at),
  );
  const [quickTagOpen, setQuickTagOpen] = useState(false);
  const [quickTagName, setQuickTagName] = useState('');
  const [quickTagColor, setQuickTagColor] = useState<TagColor>('yellow');
  const [quickTagError, setQuickTagError] = useState<string | null>(null);

  const [formError, setFormError] = useState<string | null>(null);
  const [conflictDraft, setConflictDraft] = useState<ConflictDraft | null>(null);
  const [conflictRefreshed, setConflictRefreshed] = useState(false);
  const [pullingLatest, setPullingLatest] = useState(false);
  const [createdLink, setCreatedLink] = useState<AdminLink | null>(null);

  function toggleTag(tagId: number) {
    setFormError(null);
    setSelectedTagIds((prev) => {
      if (prev.includes(tagId)) {
        return prev.filter((id) => id !== tagId);
      }
      if (prev.length >= MAX_TAGS_PER_LINK) {
        setFormError(`单条短链最多关联 ${MAX_TAGS_PER_LINK} 个标签`);
        return prev;
      }
      return [...prev, tagId];
    });
  }

  async function handleQuickCreateTag() {
    const trimmed = quickTagName.trim();
    if (!trimmed) {
      setQuickTagError('标签名称不能为空');
      return;
    }
    if (hasControlChar(trimmed)) {
      setQuickTagError('标签名称不能包含控制字符');
      return;
    }
    if (utf8Encoder.encode(trimmed).length > MAX_TAG_NAME_BYTES) {
      setQuickTagError(`标签名称长度不能超过 ${MAX_TAG_NAME_BYTES} 字节`);
      return;
    }
    setQuickTagError(null);
    try {
      const created = await createTag.mutateAsync({ name: trimmed, color: quickTagColor });
      setQuickTagName('');
      setQuickTagOpen(false);
      setSelectedTagIds((prev) =>
        prev.includes(created.id) || prev.length >= MAX_TAGS_PER_LINK
          ? prev
          : [...prev, created.id],
      );
      toast.success(`已新建并选中标签 #${created.name}`);
    } catch (err) {
      setQuickTagError(getErrorMessage(err));
    }
  }

  function handleQuickTagKeyDown(e: KeyboardEvent<HTMLInputElement>) {
    if (e.key === 'Enter') {
      e.preventDefault();
      e.stopPropagation();
      void handleQuickCreateTag();
    }
  }

  function buildValidatedEditPayload(
    draft: ConflictDraft,
    referenceLink: AdminLink,
  ): UpdateLinkInput | null {
    const trimmedUrl = draft.url.trim();
    if (!trimmedUrl) {
      setFormError('请输入有效的 http 或 https 目标地址');
      return null;
    }
    const trimmedTitle = draft.title.trim();
    if (hasControlChar(trimmedTitle)) {
      setFormError('标题不能包含控制字符');
      return null;
    }
    if (utf8Encoder.encode(trimmedTitle).length > MAX_LINK_TITLE_BYTES) {
      setFormError(`标题长度不能超过 ${MAX_LINK_TITLE_BYTES} 字节`);
      return null;
    }
    const expResult = resolveExpiration(draft.expiration, referenceLink.expires_at);
    if (expResult.action === 'error') {
      setFormError(expResult.message);
      return null;
    }
    const payload: UpdateLinkInput = {
      url: trimmedUrl,
      title: trimmedTitle,
    };
    if (expResult.action === 'clear') {
      payload.expires_at = null;
    } else if (expResult.action === 'set') {
      payload.expires_at = expResult.iso;
    }
    const referenceTagIds = (referenceLink.tags ?? []).map((t) => t.id);
    if (!sameTagSelection(draft.tagIds, referenceTagIds)) {
      payload.tag_ids = draft.tagIds;
    }
    if (typeof referenceLink.version === 'number' && referenceLink.version > 0) {
      payload.expected_version = referenceLink.version;
    }
    return payload;
  }

  async function submitUpdate(code: string, payload: UpdateLinkInput, draft: ConflictDraft) {
    setFormError(null);
    try {
      await updateLink.mutateAsync({ code, payload });
      toast.success(`已更新短链 /r/${code}`);
      onClose();
    } catch (err) {
      if (err instanceof APIError && err.status === 409) {
        setConflictDraft(draft);
        setConflictRefreshed(false);
        setFormError(getErrorMessage(err));
        return;
      }
      setFormError(getErrorMessage(err));
    }
  }

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    const trimmedUrl = url.trim();
    if (!trimmedUrl) {
      setFormError('请输入有效的 http 或 https 目标地址');
      return;
    }
    const trimmedTitle = title.trim();
    if (hasControlChar(trimmedTitle)) {
      setFormError('标题不能包含控制字符');
      return;
    }
    if (utf8Encoder.encode(trimmedTitle).length > MAX_LINK_TITLE_BYTES) {
      setFormError(`标题长度不能超过 ${MAX_LINK_TITLE_BYTES} 字节`);
      return;
    }

    if (isEdit && baseLink) {
      const draft: ConflictDraft = {
        url: trimmedUrl,
        title: trimmedTitle,
        expiration,
        tagIds: selectedTagIds,
      };
      const payload = buildValidatedEditPayload(draft, baseLink);
      if (!payload) return;
      await submitUpdate(baseLink.code, payload, draft);
      return;
    }

    const expResult = resolveExpiration(expiration);
    if (expResult.action === 'error') {
      setFormError(expResult.message);
      return;
    }
    setFormError(null);

    try {
      const created = await createLink.mutateAsync({
        url: trimmedUrl,
        ...(trimmedTitle ? { title: trimmedTitle } : {}),
        ...(expResult.action === 'set' ? { expires_at: expResult.iso } : {}),
        ...(selectedTagIds.length > 0 ? { tag_ids: selectedTagIds } : {}),
      });
      toast.success(`已生成短链 /r/${created.code}`);
      setCreatedLink(created);
    } catch (err) {
      setFormError(getErrorMessage(err));
    }
  }

  async function handlePullLatest() {
    if (!baseLink) return;
    setPullingLatest(true);
    setFormError(null);
    try {
      const latest = await fetchLinkDetail(orgId, baseLink.code);
      queryClient.setQueryData(linkKeys.detail(orgId, baseLink.code), latest);
      setBaseLink(latest);
      setUrl(latest.url);
      setTitle(latest.title ?? '');
      setSelectedTagIds((latest.tags ?? []).map((t) => t.id));
      setExpiration(createInitialExpiration('edit', latest.expires_at));
      setConflictRefreshed(true);
    } catch (err) {
      setFormError(getErrorMessage(err));
    } finally {
      setPullingLatest(false);
    }
  }

  async function handleOverwriteWithMine() {
    if (!baseLink || !conflictDraft) return;
    setPullingLatest(true);
    try {
      const latest = conflictRefreshed ? baseLink : await fetchLinkDetail(orgId, baseLink.code);
      queryClient.setQueryData(linkKeys.detail(orgId, baseLink.code), latest);
      setBaseLink(latest);
      const payload = buildValidatedEditPayload(conflictDraft, latest);
      if (!payload) return;
      await submitUpdate(latest.code, payload, conflictDraft);
    } catch (err) {
      setFormError(getErrorMessage(err));
    } finally {
      setPullingLatest(false);
    }
  }

  function handleCreateAnother() {
    setCreatedLink(null);
    setUrl('');
    setTitle('');
    setSelectedTagIds([]);
    setExpiration(createInitialExpiration('create'));
    setFormError(null);
  }

  if (createdLink) {
    const shortUrl = buildShortUrl(createdLink.code, publicBaseUrl);
    return (
      <>
        <DialogHeader>
          <div className="flex items-center gap-3">
            <CourierCat pose="success" className="size-16 shrink-0" />
            <div className="space-y-1">
              <DialogTitle>短链已生成</DialogTitle>
              <DialogDescription>复制短链或下载二维码即可分享。</DialogDescription>
            </div>
          </div>
        </DialogHeader>

        <div className="space-y-4">
          <div className="flex items-center gap-2 rounded-xl border-[1.25px] border-ink bg-hl-mint/35 px-3 py-2.5">
            <a
              href={shortUrl}
              target="_blank"
              rel="noreferrer"
              data-testid="created-short-url"
              className="min-w-0 flex-1 truncate font-mono text-sm font-bold text-ink hover:underline"
            >
              {shortUrl}
            </a>
            <ExternalLink className="size-3.5 shrink-0 text-ink-secondary" />
            <CopyButton
              value={shortUrl}
              variant="pill"
              size="sm"
              label="复制短链"
              toastMessage={`已复制 ${shortUrl}`}
            />
          </div>

          {createdLink.tags && createdLink.tags.length > 0 && (
            <div className="flex flex-wrap items-center gap-1.5">
              {createdLink.tags.map((tag) => (
                <TagBadge key={tag.id} tag={tag} size="sm" />
              ))}
            </div>
          )}

          <QRCodeCard url={appendQRMarker(shortUrl)} code={createdLink.code} />
        </div>

        <DialogFooter>
          <Button variant="outline" onClick={handleCreateAnother}>
            继续创建下一条
          </Button>
          <Button variant="highlight" onClick={onClose}>
            完成
          </Button>
        </DialogFooter>
      </>
    );
  }

  const showHttpsHint = needsHttpsPrefix(url);
  const busy = isPending || pullingLatest || createTag.isPending;

  return (
    <>
      <DialogHeader>
        <DialogTitle>
          {isEdit && baseLink ? `编辑短链 /r/${baseLink.code}` : '创建短链'}
        </DialogTitle>
        <DialogDescription className={isEdit ? undefined : 'sr-only'}>
          {isEdit && baseLink
            ? `当前版本 v${baseLink.version ?? 1} · 保存后新网址立即生效，系统将自动复检安全性。`
            : '填写目标网址、可选标题、标签与有效期。'}
        </DialogDescription>
      </DialogHeader>

      <form className="space-y-4" onSubmit={handleSubmit} noValidate>
        <div className="space-y-2">
          <Label htmlFor="link-url">目标网址</Label>
          <Input
            id="link-url"
            type="url"
            required
            autoFocus
            placeholder="https://example.com/landing?ref=ori"
            value={url}
            onChange={(e) => setUrl(e.target.value)}
          />
          {showHttpsHint && (
            <div className="flex items-center justify-between gap-2 rounded-lg border border-ink/30 bg-hl-yellow/35 px-2.5 py-1.5 text-xs text-ink">
              <span>检测到未带协议头，需要补全为 https:// 吗？</span>
              <button
                type="button"
                onClick={() => setUrl(`https://${url.trim()}`)}
                className="inline-flex shrink-0 items-center gap-1 rounded-md border border-ink bg-card px-2 py-0.5 font-medium hover:bg-hl-yellow cursor-pointer"
              >
                <Sparkles className="size-3" />
                补全协议
              </button>
            </div>
          )}
        </div>

        <div className="space-y-2">
          <Label htmlFor="link-title">标题 / 备注（可选）</Label>
          <Input
            id="link-title"
            type="text"
            placeholder="例如：2026 春季发布会主落地页"
            value={title}
            onChange={(e) => setTitle(e.target.value)}
          />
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

          {quickTagOpen && (
            <div className="space-y-2 rounded-xl border border-dashed border-ink/50 bg-paper-warm/60 p-2.5">
              <div className="flex items-center gap-2">
                <Input
                  aria-label="快捷新建标签名称"
                  value={quickTagName}
                  onChange={(e) => setQuickTagName(e.target.value)}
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
              {quickTagError && <p className="text-xs text-stamp-red">{quickTagError}</p>}
            </div>
          )}
        </div>

        <ExpirationPicker
          id="link-expires"
          mode={isEdit ? 'edit' : 'create'}
          initialIso={baseLink?.expires_at}
          value={expiration}
          onChange={setExpiration}
        />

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

        {formError && <ErrorAlert compact message={formError} />}

        <DialogFooter>
          <Button variant="outline" disabled={busy} onClick={onCancel}>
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
