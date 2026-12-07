import {
  Ban,
  CheckCircle2,
  ChevronDown,
  Plus,
  RotateCcw,
  Tag as TagIcon,
  Trash2,
  X,
} from 'lucide-react';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { Button } from '@/components/ui/button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { translateAPIError } from '@/lib/error-messages';
import { formatShortLabel } from '@/lib/short-url';
import type { BulkLinkAction, Tag } from './api';
import { TagBadge } from './TagBadge';
import {
  BULK_ACTION_LABELS,
  type BulkActionAggregatedResult,
  type SelectedLinkItem,
} from './useLinksBulkSelection';

interface BulkPartialFailureBannerProps {
  bulkResult: BulkActionAggregatedResult | null;
  onDismiss: () => void;
}

export function BulkPartialFailureBanner({ bulkResult, onDismiss }: BulkPartialFailureBannerProps) {
  if (!bulkResult || bulkResult.failed_count === 0) return null;

  return (
    <div
      role="alert"
      className="rounded-xl border-[1.25px] border-ink bg-hl-yellow/35 px-4 py-3 text-xs"
    >
      <div className="flex items-start justify-between gap-3">
        <div className="space-y-1.5">
          <p className="font-semibold text-ink">
            批量{BULK_ACTION_LABELS[bulkResult.action]}部分完成：成功 {bulkResult.succeeded_count}{' '}
            条，失败 {bulkResult.failed_count} 条
          </p>
          <ul className="space-y-1 text-ink-secondary">
            {bulkResult.failed.map((item) => (
              <li key={item.key} className="flex flex-wrap items-center gap-1.5">
                <code className="rounded bg-card px-1.5 py-0.5 font-mono font-semibold text-ink">
                  {formatShortLabel(item.code, undefined, item.domainHost)}
                </code>
                <span>{translateAPIError(item.message, item.status, item.error_code)}</span>
              </li>
            ))}
          </ul>
        </div>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          aria-label="关闭批量结果提示"
          className="h-7 px-2 text-xs text-ink-secondary"
          onClick={onDismiss}
        >
          <X className="size-3.5" />
        </Button>
      </div>
    </div>
  );
}

interface BulkActionBarProps {
  trashed: boolean;
  orgTags: Tag[];
  selectedItems: SelectedLinkItem[];
  allSelectedLoaded: boolean;
  isPending: boolean;
  bulkPurging: boolean;
  onBulkPurgingChange: (open: boolean) => void;
  onToggleSelectAll: () => void;
  onExecuteBulkAction: (
    action: BulkLinkAction,
    items: SelectedLinkItem[],
    tagIds?: number[],
  ) => Promise<void>;
  onExitSelectionMode: () => void;
}

export function BulkActionBar({
  trashed,
  orgTags,
  selectedItems,
  allSelectedLoaded,
  isPending,
  bulkPurging,
  onBulkPurgingChange,
  onToggleSelectAll,
  onExecuteBulkAction,
  onExitSelectionMode,
}: BulkActionBarProps) {
  return (
    <>
      <div
        role="region"
        aria-label="批量操作栏"
        className="sticky bottom-5 z-20 mx-auto flex w-fit max-w-full flex-wrap items-center justify-center gap-2 rounded-2xl border-[1.5px] border-ink bg-card px-3.5 py-2 ink-shadow ori-fade-up"
      >
        <div className="flex items-center gap-2 text-xs font-medium text-ink">
          <span className="rounded-full border border-ink/80 bg-hl-yellow px-2.5 py-0.5 text-xs font-bold tabular-nums text-ink">
            已选 {selectedItems.length} 条
          </span>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-7 px-2 text-xs text-ink"
            disabled={isPending}
            onClick={onToggleSelectAll}
          >
            {allSelectedLoaded ? '取消全选' : '全选已加载'}
          </Button>
        </div>

        {selectedItems.length === 0 ? (
          <span className="text-xs text-ink-secondary">点击卡片或邮票选择，按住 Shift 可连选</span>
        ) : (
          <div className="flex flex-wrap items-center gap-1.5">
            {!trashed ? (
              <>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="h-8 text-xs"
                  disabled={isPending}
                  onClick={() => void onExecuteBulkAction('enable', selectedItems)}
                >
                  <CheckCircle2 className="size-3.5" />
                  启用
                </Button>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="h-8 text-xs"
                  disabled={isPending}
                  onClick={() => void onExecuteBulkAction('disable', selectedItems)}
                >
                  <Ban className="size-3.5" />
                  停用
                </Button>
                {orgTags.length > 0 && (
                  <DropdownMenu>
                    <DropdownMenuTrigger asChild>
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        className="h-8 text-xs"
                        disabled={isPending}
                      >
                        <TagIcon className="size-3.5" />
                        标签
                        <ChevronDown className="size-3.5" />
                      </Button>
                    </DropdownMenuTrigger>
                    <DropdownMenuContent
                      side="top"
                      align="center"
                      className="max-h-72 w-52 overflow-y-auto"
                    >
                      <DropdownMenuLabel>添加标签</DropdownMenuLabel>
                      {orgTags.map((tag) => (
                        <DropdownMenuItem
                          key={`add-${tag.id}`}
                          aria-label={`添加标签 ${tag.name}`}
                          onSelect={() =>
                            void onExecuteBulkAction('add_tags', selectedItems, [tag.id])
                          }
                        >
                          <Plus className="size-3.5 text-ink-secondary" />
                          <TagBadge tag={tag} size="xs" />
                        </DropdownMenuItem>
                      ))}
                      <DropdownMenuSeparator />
                      <DropdownMenuLabel>移除标签</DropdownMenuLabel>
                      {orgTags.map((tag) => (
                        <DropdownMenuItem
                          key={`remove-${tag.id}`}
                          aria-label={`移除标签 ${tag.name}`}
                          onSelect={() =>
                            void onExecuteBulkAction('remove_tags', selectedItems, [tag.id])
                          }
                        >
                          <X className="size-3.5 text-ink-secondary" />
                          <TagBadge tag={tag} size="xs" />
                        </DropdownMenuItem>
                      ))}
                    </DropdownMenuContent>
                  </DropdownMenu>
                )}
                <Button
                  type="button"
                  variant="destructiveOutline"
                  size="sm"
                  className="h-8 text-xs"
                  disabled={isPending}
                  onClick={() => void onExecuteBulkAction('delete', selectedItems)}
                >
                  <Trash2 className="size-3.5" />
                  移入回收站
                </Button>
              </>
            ) : (
              <>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="h-8 border-ink/80 bg-hl-mint/35 text-xs hover:border-ink hover:bg-hl-mint"
                  disabled={isPending}
                  onClick={() => void onExecuteBulkAction('restore', selectedItems)}
                >
                  <RotateCcw className="size-3.5" />
                  恢复
                </Button>
                <Button
                  type="button"
                  variant="destructiveOutline"
                  size="sm"
                  className="h-8 text-xs"
                  disabled={isPending}
                  onClick={() => onBulkPurgingChange(true)}
                >
                  <Trash2 className="size-3.5" />
                  彻底删除
                </Button>
              </>
            )}
          </div>
        )}

        <div className="flex items-center border-l border-border-soft pl-1.5">
          <Tooltip>
            <TooltipTrigger asChild>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label="退出批量选择"
                className="size-7 text-ink-secondary hover:text-ink"
                disabled={isPending}
                onClick={onExitSelectionMode}
              >
                <X className="size-3.5" />
              </Button>
            </TooltipTrigger>
            <TooltipContent>清空并退出 (Esc)</TooltipContent>
          </Tooltip>
        </div>
      </div>

      <ConfirmDialog
        open={bulkPurging}
        onOpenChange={(open) => {
          if (!open) onBulkPurgingChange(false);
        }}
        title={`彻底删除选中的 ${selectedItems.length} 条短链？`}
        description="彻底删除后将永久销毁主记录并异步清除历史统计数据，无法恢复。"
        confirmLabel="确认彻底删除"
        pending={isPending}
        onConfirm={async () => {
          await onExecuteBulkAction('permanent_delete', selectedItems);
          onBulkPurgingChange(false);
        }}
      />
    </>
  );
}
