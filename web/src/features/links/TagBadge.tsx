import { X } from 'lucide-react';
import { cn } from '@/lib/cn';
import type { LinkTag } from './api';
import { TAG_COLOR_META } from './tag-colors';

interface TagBadgeProps {
  tag: LinkTag;
  active?: boolean;
  onClick?: () => void;
  onRemove?: () => void;
  size?: 'xs' | 'sm';
}

export function TagBadge({ tag, active = false, onClick, onRemove, size = 'xs' }: TagBadgeProps) {
  const meta = TAG_COLOR_META[tag.color] ?? TAG_COLOR_META.slate;
  const baseClass = cn(
    'inline-flex max-w-full items-center gap-1 rounded-md border font-medium leading-none transition-all',
    size === 'xs' ? 'px-1.5 py-0.5 text-xs' : 'px-2 py-1 text-xs',
    meta.badgeClass,
    active && 'ring-2 ring-ink font-bold',
  );

  if (onClick) {
    return (
      <button
        type="button"
        onClick={onClick}
        aria-pressed={active}
        className={cn(
          baseClass,
          'cursor-pointer hover:border-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink',
        )}
      >
        <span className="truncate max-w-[140px]" title={`#${tag.name}`}>
          #{tag.name}
        </span>
      </button>
    );
  }

  return (
    <span className={baseClass}>
      <span className="truncate max-w-[140px]" title={`#${tag.name}`}>
        #{tag.name}
      </span>
      {onRemove && (
        <button
          type="button"
          aria-label={`移除标签 ${tag.name}`}
          onClick={onRemove}
          className="inline-flex size-3.5 items-center justify-center rounded-sm hover:bg-ink/10 cursor-pointer"
        >
          <X className="size-2.5" />
        </button>
      )}
    </span>
  );
}
