import { type FormEvent, useState } from 'react';
import { Check, Pencil, Plus, Tag as TagIcon, Trash2, X } from 'lucide-react';
import { toast } from 'sonner';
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
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { MAX_TAG_NAME_BYTES, MAX_TAGS_PER_TENANT } from '@/lib/constants';
import { type Tag, type TagColor, useCreateTag, useDeleteTag, useTags, useUpdateTag } from './api';
import { TAG_COLOR_META, TAG_COLOR_OPTIONS } from './tag-colors';
import { TagBadge } from './TagBadge';

const utf8Encoder = new TextEncoder();

function validateTagNameInput(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return '标签名称不能为空';
  for (let i = 0; i < trimmed.length; i += 1) {
    const code = trimmed.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return '标签名称不能包含控制字符';
  }
  if (utf8Encoder.encode(trimmed).length > MAX_TAG_NAME_BYTES) {
    return `标签名称长度不能超过 ${MAX_TAG_NAME_BYTES} 字节`;
  }
  return null;
}

interface TagManagerDialogProps {
  orgId: number;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  writable: boolean;
  onTagDeleted?: (tagId: number) => void;
}

export function TagManagerDialog({
  orgId,
  open,
  onOpenChange,
  writable,
  onTagDeleted,
}: TagManagerDialogProps) {
  const createTag = useCreateTag(orgId);
  const updateTag = useUpdateTag(orgId);
  const deleteTag = useDeleteTag(orgId);
  const busy = createTag.isPending || updateTag.isPending || deleteTag.isPending;

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && busy) return;
    onOpenChange(nextOpen);
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent className="max-w-lg">
        {open && (
          <TagManagerInner
            key={`tags-${orgId}`}
            orgId={orgId}
            writable={writable}
            createTag={createTag}
            updateTag={updateTag}
            deleteTag={deleteTag}
            busy={busy}
            onTagDeleted={onTagDeleted}
            onClose={() => onOpenChange(false)}
          />
        )}
      </DialogContent>
    </Dialog>
  );
}

interface TagManagerInnerProps {
  orgId: number;
  writable: boolean;
  createTag: ReturnType<typeof useCreateTag>;
  updateTag: ReturnType<typeof useUpdateTag>;
  deleteTag: ReturnType<typeof useDeleteTag>;
  busy: boolean;
  onTagDeleted?: (tagId: number) => void;
  onClose: () => void;
}

function TagManagerInner({
  orgId,
  writable,
  createTag,
  updateTag,
  deleteTag,
  busy,
  onTagDeleted,
  onClose,
}: TagManagerInnerProps) {
  const tagsQuery = useTags(orgId);
  const tags = tagsQuery.data ?? [];

  const [newName, setNewName] = useState('');
  const [newColor, setNewColor] = useState<TagColor>('yellow');
  const [formError, setFormError] = useState<string | null>(null);

  const [editingId, setEditingId] = useState<number | null>(null);
  const [editName, setEditName] = useState('');
  const [editColor, setEditColor] = useState<TagColor>('slate');
  const [deletingTag, setDeletingTag] = useState<Tag | null>(null);

  const limitReached = tags.length >= MAX_TAGS_PER_TENANT;

  async function handleCreate(e: FormEvent) {
    e.preventDefault();
    const errMsg = validateTagNameInput(newName);
    if (errMsg) {
      setFormError(errMsg);
      return;
    }
    setFormError(null);
    try {
      const created = await createTag.mutateAsync({ name: newName.trim(), color: newColor });
      setNewName('');
      toast.success(`已创建标签 #${created.name}`);
    } catch (err) {
      setFormError(getErrorMessage(err));
    }
  }

  function startEdit(tag: Tag) {
    setEditingId(tag.id);
    setEditName(tag.name);
    setEditColor(tag.color);
    setFormError(null);
  }

  async function handleSaveEdit(tag: Tag) {
    const errMsg = validateTagNameInput(editName);
    if (errMsg) {
      setFormError(errMsg);
      return;
    }
    setFormError(null);
    try {
      const trimmed = editName.trim();
      const updated = await updateTag.mutateAsync({
        tagId: tag.id,
        payload: {
          ...(trimmed !== tag.name ? { name: trimmed } : {}),
          ...(editColor !== tag.color ? { color: editColor } : {}),
        },
      });
      setEditingId(null);
      toast.success(`已更新标签 #${updated.name}`);
    } catch (err) {
      setFormError(getErrorMessage(err));
    }
  }

  async function handleConfirmDelete() {
    if (!deletingTag) return;
    const deletedId = deletingTag.id;
    const deletedName = deletingTag.name;
    try {
      await deleteTag.mutateAsync(deletedId);
      onTagDeleted?.(deletedId);
      toast.success(`已删除标签 #${deletedName}`);
      if (editingId === deletedId) setEditingId(null);
      setDeletingTag(null);
    } catch (err) {
      toast.error(getErrorMessage(err));
    }
  }

  return (
    <>
      <DialogHeader>
        <DialogTitle className="flex items-center gap-2">
          <TagIcon className="size-4" />
          管理组织标签
        </DialogTitle>
        <DialogDescription>
          已建 {tags.length}/{MAX_TAGS_PER_TENANT} 个标签 ·
          删除标签仅清理短链关联，不会删除或停用任何短链。
        </DialogDescription>
      </DialogHeader>

      {writable && (
        <form
          onSubmit={handleCreate}
          noValidate
          className="space-y-3 rounded-xl border border-ink/40 bg-paper-warm/50 p-3"
        >
          <div className="flex flex-col gap-2 sm:flex-row sm:items-end">
            <div className="min-w-0 flex-1 space-y-1">
              <Label htmlFor="new-tag-name" className="text-xs">
                新标签名称
              </Label>
              <Input
                id="new-tag-name"
                value={newName}
                onChange={(e) => setNewName(e.target.value)}
                disabled={busy || limitReached}
                placeholder={limitReached ? '组织标签已达上限' : '例如：春季大促 / 官网导航'}
                className="h-8 text-xs"
              />
            </div>
            <Button
              type="submit"
              size="sm"
              variant="highlight"
              disabled={busy || limitReached}
              className="h-8 shrink-0 text-xs"
            >
              <Plus className="size-3.5" />
              新建标签
            </Button>
          </div>

          <div
            className="flex flex-wrap items-center gap-1.5"
            role="group"
            aria-label="选择标签颜色"
          >
            {TAG_COLOR_OPTIONS.map((color) => {
              const meta = TAG_COLOR_META[color];
              const selected = newColor === color;
              return (
                <button
                  key={color}
                  type="button"
                  title={meta.label}
                  aria-label={`选择颜色 ${meta.label}`}
                  aria-pressed={selected}
                  onClick={() => setNewColor(color)}
                  className={cn(
                    'inline-flex size-6 items-center justify-center rounded-full border transition-transform cursor-pointer',
                    meta.swatchClass,
                    selected ? 'scale-110 border-ink ring-2 ring-ink' : 'border-ink/45',
                  )}
                >
                  {selected && <Check className="size-3 text-ink" />}
                </button>
              );
            })}
          </div>
        </form>
      )}

      {formError && <ErrorAlert compact message={formError} />}

      {tagsQuery.isError && (
        <ErrorAlert
          compact
          message={`加载标签失败：${getErrorMessage(tagsQuery.error)}`}
          error={tagsQuery.error}
          onRetry={() => void tagsQuery.refetch()}
        />
      )}

      <div className="max-h-72 space-y-2 overflow-y-auto pr-1">
        {tags.length === 0 ? (
          <p className="py-6 text-center text-xs text-muted-foreground">
            当前组织还没有标签，在上方创建一个以便给短链分类。
          </p>
        ) : (
          tags.map((tag) => {
            const isEditing = editingId === tag.id;
            return (
              <div
                key={tag.id}
                className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-border-soft bg-card px-3 py-2"
              >
                {isEditing ? (
                  <div className="flex min-w-0 flex-1 flex-col gap-2">
                    <div className="flex items-center gap-2">
                      <Input
                        aria-label={`编辑标签 ${tag.name} 名称`}
                        value={editName}
                        onChange={(e) => setEditName(e.target.value)}
                        className="h-7 flex-1 text-xs"
                      />
                      <Button
                        type="button"
                        size="sm"
                        variant="highlight"
                        disabled={busy || (editName.trim() === tag.name && editColor === tag.color)}
                        onClick={() => void handleSaveEdit(tag)}
                        className="h-7 px-2 text-xs"
                      >
                        <Check className="size-3" />
                        保存
                      </Button>
                      <Button
                        type="button"
                        size="sm"
                        variant="ghost"
                        disabled={busy}
                        onClick={() => {
                          setEditingId(null);
                          setFormError(null);
                        }}
                        className="h-7 px-2 text-xs"
                      >
                        <X className="size-3" />
                        取消
                      </Button>
                    </div>
                    <div className="flex items-center gap-1.5">
                      {TAG_COLOR_OPTIONS.map((color) => {
                        const meta = TAG_COLOR_META[color];
                        const selected = editColor === color;
                        return (
                          <button
                            key={color}
                            type="button"
                            aria-label={`编辑颜色 ${meta.label}`}
                            aria-pressed={selected}
                            onClick={() => setEditColor(color)}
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
                  </div>
                ) : (
                  <>
                    <div className="flex min-w-0 items-center gap-2">
                      <TagBadge tag={tag} size="sm" />
                      <span className="text-[11px] text-muted-foreground tabular-nums">
                        {tag.link_count} 条短链
                      </span>
                    </div>
                    {writable && (
                      <div className="flex items-center gap-1">
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          aria-label={`编辑标签 ${tag.name}`}
                          disabled={busy}
                          onClick={() => startEdit(tag)}
                          className="h-7 px-2 text-xs"
                        >
                          <Pencil className="size-3" />
                        </Button>
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          aria-label={`删除标签 ${tag.name}`}
                          disabled={busy}
                          onClick={() => setDeletingTag(tag)}
                          className="h-7 px-2 text-xs text-stamp-red hover:bg-red-50 hover:text-stamp-red"
                        >
                          <Trash2 className="size-3" />
                        </Button>
                      </div>
                    )}
                  </>
                )}
              </div>
            );
          })
        )}
      </div>

      <DialogFooter>
        <Button variant="outline" disabled={busy} onClick={onClose}>
          关闭
        </Button>
      </DialogFooter>

      <ConfirmDialog
        open={deletingTag !== null}
        onOpenChange={(nextOpen) => {
          if (!nextOpen) setDeletingTag(null);
        }}
        title={`删除标签 #${deletingTag?.name ?? ''}？`}
        description="删除后该标签将从所有短链中移除，但不会删除或停用任何短链。"
        confirmLabel="确认删除"
        pending={deleteTag.isPending}
        onConfirm={handleConfirmDelete}
      />
    </>
  );
}
