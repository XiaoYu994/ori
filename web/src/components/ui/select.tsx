import type { ComponentProps } from 'react';
import * as SelectPrimitive from '@radix-ui/react-select';
import { Check, ChevronDown } from 'lucide-react';
import { cn } from '@/lib/cn';

/*
  Radix SelectItem 禁止传入空字符串 value（会抛出运行时错误）；
  在原语边界统一映射到内部哨兵值，业务层仍可直接以 '' 表示“全部/默认”。
*/
const EMPTY_VALUE = '__ori_empty__';

export type SelectProps = ComponentProps<typeof SelectPrimitive.Root>;

export function Select({ value, defaultValue, onValueChange, ...props }: SelectProps) {
  const mappedValue = value === '' ? EMPTY_VALUE : value;
  const mappedDefaultValue = defaultValue === '' ? EMPTY_VALUE : defaultValue;

  return (
    <SelectPrimitive.Root
      value={mappedValue}
      defaultValue={mappedDefaultValue}
      onValueChange={
        onValueChange ? (next) => onValueChange(next === EMPTY_VALUE ? '' : next) : undefined
      }
      {...props}
    />
  );
}

export const SelectValue = SelectPrimitive.Value;
export const SelectGroup = SelectPrimitive.Group;

export function SelectTrigger({
  className,
  children,
  ...props
}: ComponentProps<typeof SelectPrimitive.Trigger>) {
  return (
    <SelectPrimitive.Trigger
      className={cn(
        'inline-flex h-9 items-center justify-between gap-2 rounded-lg border-[1.25px] border-ink/80 bg-card px-3 py-1 text-sm text-ink transition-colors hover:border-ink focus-visible:border-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink focus-visible:ring-offset-1 focus-visible:ring-offset-paper disabled:cursor-not-allowed disabled:bg-paper-warm disabled:opacity-60 cursor-pointer whitespace-nowrap [&>span]:truncate',
        className,
      )}
      {...props}
    >
      {children}
      <SelectPrimitive.Icon asChild>
        <ChevronDown aria-hidden="true" className="size-4 shrink-0 text-ink-secondary" />
      </SelectPrimitive.Icon>
    </SelectPrimitive.Trigger>
  );
}

export function SelectContent({
  className,
  children,
  position = 'popper',
  sideOffset = 6,
  ...props
}: ComponentProps<typeof SelectPrimitive.Content>) {
  return (
    <SelectPrimitive.Portal>
      <SelectPrimitive.Content
        position={position}
        sideOffset={sideOffset}
        className={cn(
          'ori-popover-animate z-50 min-w-[var(--radix-select-trigger-width)] overflow-hidden rounded-xl border-[1.5px] border-ink bg-popover text-popover-foreground ink-shadow-sm',
          className,
        )}
        {...props}
      >
        <SelectPrimitive.Viewport className="max-h-72 overflow-y-auto p-1">
          {children}
        </SelectPrimitive.Viewport>
      </SelectPrimitive.Content>
    </SelectPrimitive.Portal>
  );
}

export function SelectLabel({ className, ...props }: ComponentProps<typeof SelectPrimitive.Label>) {
  return (
    <SelectPrimitive.Label
      className={cn('px-2 py-1 text-xs font-medium text-muted-foreground', className)}
      {...props}
    />
  );
}

export function SelectItem({
  className,
  children,
  value,
  ...props
}: ComponentProps<typeof SelectPrimitive.Item>) {
  const mappedValue = value === '' ? EMPTY_VALUE : value;
  return (
    <SelectPrimitive.Item
      value={mappedValue}
      className={cn(
        'relative flex w-full cursor-pointer select-none items-center rounded-lg py-1.5 pl-7 pr-2.5 text-sm text-ink outline-none focus:bg-hl-yellow/45 data-[disabled]:pointer-events-none data-[disabled]:opacity-45',
        className,
      )}
      {...props}
    >
      <span className="absolute left-2 flex size-3.5 items-center justify-center">
        <SelectPrimitive.ItemIndicator>
          <Check className="size-3.5" />
        </SelectPrimitive.ItemIndicator>
      </span>
      <SelectPrimitive.ItemText>{children}</SelectPrimitive.ItemText>
    </SelectPrimitive.Item>
  );
}
