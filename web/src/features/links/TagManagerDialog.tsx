import { useState } from 'react';
import { zodResolver } from '@hookform/resolvers/zod';
import { Check, Pencil, Plus, Tag as TagIcon, Trash2, X } from 'lucide-react';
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
import { Skeleton } from '@/components/ui/skeleton';
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { MAX_TAG_NAME_BYTES, MAX_TAGS_PER_TENANT } from '@/lib/constants';
import {
  applyServerFieldError,
  type FormError,
  hasControlChars,
  utf8ByteLength,
} from '@/lib/form-helpers';
import { useDraftIdempotencyKey } from '@/lib/use-idempotency-key';
import { type Tag, type TagColor, useCreateTag, useDeleteTag, useTags, useUpdateTag } from './api';
import { TAG_COLOR_META, TAG_COLOR_OPTIONS } from './tag-colors';
import { TagBadge } from './TagBadge';

const tagColorSchema = z.enum(['slate', 'yellow', 'mint', 'peach', 'sky', 'rose', 'violet']);

const tagFormSchema = z.object({
  name: z
    .string()
    .refine((v) => v.trim().length > 0, '标签名称不能为空')
    .refine((v) => !hasControlChars(v.trim()), '标签名称不能包含控制字符')
    .refine(
      (v) => utf8ByteLength(v.trim()) <= MAX_TAG_NAME_BYTES,
      `标签名称长度不能超过 ${MAX_TAG_NAME_BYTES} 字节`,
    ),
  color: tagColorSchema,
});

type TagFormValues = z.infer<typeof tagFormSchema>;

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

  return (
    <TagManagerDialogShell
      orgId={orgId}
      open={open}
      onOpenChange={onOpenChange}
      writable={writable}
      createTag={createTag}
      updateTag={updateTag}
      deleteTag={deleteTag}
      busy={busy}
      onTagDeleted={onTagDeleted}
    />
  );
}

interface TagManagerDialogShellProps {
  orgId: number;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  writable: boolean;
  createTag: ReturnType<typeof useCreateTag>;
  updateTag: ReturnType<typeof useUpdateTag>;
  deleteTag: ReturnType<typeof useDeleteTag>;
  busy: boolean;
  onTagDeleted?: (tagId: number) => void;
}

function TagManagerDialogShell({
  orgId,
  open,
  onOpenChange,
  writable,
  createTag,
  updateTag,
  deleteTag,
  busy,
  onTagDeleted,
}: TagManagerDialogShellProps) {
  const [hasUnsaved, setHasUnsaved] = useState(false);
  const [confirmDiscard, setConfirmDiscard] = useState(false);

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && busy) return;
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
              onDirtyChange={setHasUnsaved}
              onRequestClose={() => handleOpenChange(false)}
            />
          )}
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={confirmDiscard}
        onOpenChange={setConfirmDiscard}
        destructive={false}
        title="放弃未保存的标签修改？"
        description="标签输入区仍有尚未提交的内容，关闭后修改将会丢失。"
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

interface TagManagerInnerProps {
  orgId: number;
  writable: boolean;
  createTag: ReturnType<typeof useCreateTag>;
  updateTag: ReturnType<typeof useUpdateTag>;
  deleteTag: ReturnType<typeof useDeleteTag>;
  busy: boolean;
  onTagDeleted?: (tagId: number) => void;
  onDirtyChange: (dirty: boolean) => void;
  onRequestClose: () => void;
}

function TagManagerInner({
  orgId,
  writable,
  createTag,
  updateTag,
  deleteTag,
  busy,
  onTagDeleted,
  onDirtyChange,
  onRequestClose,
}: TagManagerInnerProps) {
  const tagsQuery = useTags(orgId);
  const tags = tagsQuery.data ?? [];

  const [formError, setFormError] = useState<FormError | null>(null);
  const [editingTag, setEditingTag] = useState<Tag | null>(null);
  const [deletingTag, setDeletingTag] = useState<Tag | null>(null);
  const createIdem = useDraftIdempotencyKey();

  const createForm = useForm<TagFormValues>({
    resolver: zodResolver(tagFormSchema),
    defaultValues: { name: '', color: 'yellow' },
  });

  const editForm = useForm<TagFormValues>({
    resolver: zodResolver(tagFormSchema),
    defaultValues: { name: '', color: 'slate' },
  });

  const createColor = createForm.watch('color');
  const editName = editForm.watch('name');
  const editColor = editForm.watch('color');

  function syncDirty(
    nextCreateDirty = createForm.formState.isDirty,
    nextEditing = editingTag,
    nextEditDirty = editForm.formState.isDirty,
  ) {
    onDirtyChange(nextCreateDirty || (nextEditing !== null && nextEditDirty));
  }

  const limitReached = tags.length >= MAX_TAGS_PER_TENANT;

  async function onCreateSubmit(values: TagFormValues) {
    const trimmed = values.name.trim();
    setFormError(null);
    try {
      const created = await createTag.mutateAsync({
        name: trimmed,
        color: values.color,
        idempotencyKey: createIdem.getKey(`${trimmed}:${values.color}`),
      });
      createIdem.reset();
      createForm.reset({ name: '', color: values.color });
      syncDirty(false, editingTag, editForm.formState.isDirty);
      toast.success(`已创建标签 #${created.name}`);
    } catch (err) {
      setFormError(applyServerFieldError(err, createForm.setError, ['name', 'color']));
    }
  }

  function startEdit(tag: Tag) {
    setEditingTag(tag);
    editForm.reset({ name: tag.name, color: tag.color });
    setFormError(null);
    onDirtyChange(createForm.formState.isDirty);
  }

  function cancelEdit() {
    setEditingTag(null);
    editForm.reset({ name: '', color: 'slate' });
    setFormError(null);
    onDirtyChange(createForm.formState.isDirty);
  }

  async function onEditSubmit(tag: Tag, values: TagFormValues) {
    setFormError(null);
    const trimmed = values.name.trim();
    try {
      const updated = await updateTag.mutateAsync({
        tagId: tag.id,
        payload: {
          ...(trimmed !== tag.name ? { name: trimmed } : {}),
          ...(values.color !== tag.color ? { color: values.color } : {}),
        },
      });
      setEditingTag(null);
      editForm.reset({ name: '', color: 'slate' });
      onDirtyChange(createForm.formState.isDirty);
      toast.success(`已更新标签 #${updated.name}`);
    } catch (err) {
      setFormError(applyServerFieldError(err, editForm.setError, ['name', 'color']));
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
      if (editingTag?.id === deletedId) {
        cancelEdit();
      }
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
          onSubmit={createForm.handleSubmit(onCreateSubmit)}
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
                disabled={busy || limitReached}
                placeholder={limitReached ? '组织标签已达上限' : '例如：春季大促 / 官网导航'}
                className="h-8 text-xs"
                aria-invalid={Boolean(createForm.formState.errors.name)}
                {...createForm.register('name', {
                  onChange: (e: React.ChangeEvent<HTMLInputElement>) => {
                    setFormError(null);
                    onDirtyChange(
                      e.target.value.length > 0 ||
                        (editingTag !== null && editForm.formState.isDirty),
                    );
                  },
                })}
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
          {createForm.formState.errors.name?.message && (
            <p role="alert" className="text-xs font-medium text-stamp-red">
              {createForm.formState.errors.name.message}
            </p>
          )}

          <div
            className="flex flex-wrap items-center gap-1.5"
            role="group"
            aria-label="选择标签颜色"
          >
            {TAG_COLOR_OPTIONS.map((color: TagColor) => {
              const meta = TAG_COLOR_META[color];
              const selected = createColor === color;
              return (
                <button
                  key={color}
                  type="button"
                  title={meta.label}
                  aria-label={`选择颜色 ${meta.label}`}
                  aria-pressed={selected}
                  onClick={() => createForm.setValue('color', color, { shouldDirty: false })}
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

      {formError && <ErrorAlert compact message={formError.message} error={formError.error} />}

      {tagsQuery.isError && (
        <ErrorAlert
          compact
          message={`加载标签失败：${getErrorMessage(tagsQuery.error)}`}
          error={tagsQuery.error}
          onRetry={() => void tagsQuery.refetch()}
        />
      )}

      {tagsQuery.isPending ? (
        <div className="space-y-2 py-1" aria-label="正在加载标签列表">
          <Skeleton className="h-10 w-full rounded-xl" />
          <Skeleton className="h-10 w-full rounded-xl" />
          <Skeleton className="h-10 w-full rounded-xl" />
        </div>
      ) : tagsQuery.isError && !tagsQuery.data ? null : (
        <div className="max-h-72 space-y-2 overflow-y-auto pr-1">
          {tags.length === 0 ? (
            <p className="py-6 text-center text-xs text-muted-foreground">
              当前组织还没有标签，在上方创建一个以便给短链分类。
            </p>
          ) : (
            tags.map((tag) => {
              const isEditing = editingTag?.id === tag.id;
              return (
                <div
                  key={tag.id}
                  className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-border-soft bg-card px-3 py-2"
                >
                  {isEditing ? (
                    <form
                      onSubmit={editForm.handleSubmit((vals) => onEditSubmit(tag, vals))}
                      noValidate
                      className="flex min-w-0 flex-1 flex-col gap-2"
                    >
                      <div className="flex items-center gap-2">
                        <Input
                          aria-label={`编辑标签 ${tag.name} 名称`}
                          aria-invalid={Boolean(editForm.formState.errors.name)}
                          className="h-7 flex-1 text-xs"
                          {...editForm.register('name', {
                            onChange: (e: React.ChangeEvent<HTMLInputElement>) => {
                              setFormError(null);
                              onDirtyChange(
                                createForm.formState.isDirty ||
                                  e.target.value !== tag.name ||
                                  editColor !== tag.color,
                              );
                            },
                          })}
                        />
                        <Button
                          type="submit"
                          size="sm"
                          variant="highlight"
                          disabled={
                            busy || (editName.trim() === tag.name && editColor === tag.color)
                          }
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
                          onClick={cancelEdit}
                          className="h-7 px-2 text-xs"
                        >
                          <X className="size-3" />
                          取消
                        </Button>
                      </div>
                      {editForm.formState.errors.name?.message && (
                        <p role="alert" className="text-xs font-medium text-stamp-red">
                          {editForm.formState.errors.name.message}
                        </p>
                      )}
                      <div className="flex items-center gap-1.5">
                        {TAG_COLOR_OPTIONS.map((color: TagColor) => {
                          const meta = TAG_COLOR_META[color];
                          const selected = editColor === color;
                          return (
                            <button
                              key={color}
                              type="button"
                              aria-label={`编辑颜色 ${meta.label}`}
                              aria-pressed={selected}
                              onClick={() => {
                                editForm.setValue('color', color, { shouldDirty: true });
                                onDirtyChange(
                                  createForm.formState.isDirty ||
                                    editName !== tag.name ||
                                    color !== tag.color,
                                );
                              }}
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
                    </form>
                  ) : (
                    <>
                      <div className="flex min-w-0 items-center gap-2">
                        <TagBadge tag={tag} size="sm" />
                        <span className="text-xs text-muted-foreground tabular-nums">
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
      )}

      <DialogFooter>
        <Button type="button" variant="outline" disabled={busy} onClick={onRequestClose}>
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
