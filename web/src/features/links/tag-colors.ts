import type { TagColor } from './api';

export const TAG_COLOR_META: Record<
  TagColor,
  { label: string; badgeClass: string; swatchClass: string }
> = {
  slate: {
    label: '石墨灰',
    badgeClass: 'border-ink/45 bg-paper-warm text-ink-secondary',
    swatchClass: 'bg-[#e5dfd3]',
  },
  yellow: {
    label: '柠檬黄',
    badgeClass: 'border-ink/70 bg-hl-yellow/75 text-ink',
    swatchClass: 'bg-hl-yellow',
  },
  mint: {
    label: '薄荷绿',
    badgeClass: 'border-ink/70 bg-hl-mint/75 text-ink',
    swatchClass: 'bg-hl-mint',
  },
  peach: {
    label: '蜜桃橘',
    badgeClass: 'border-ink/70 bg-hl-peach/70 text-ink',
    swatchClass: 'bg-hl-peach',
  },
  sky: {
    label: '晴空蓝',
    badgeClass: 'border-[#0284c7]/55 bg-[#e0f2fe] text-[#0c4a6e]',
    swatchClass: 'bg-[#bae6fd]',
  },
  rose: {
    label: '珊瑚红',
    badgeClass: 'border-[#e11d48]/55 bg-[#ffe4e6] text-[#881337]',
    swatchClass: 'bg-[#fecdd3]',
  },
  violet: {
    label: '浅堇紫',
    badgeClass: 'border-[#7c3aed]/55 bg-[#ede9fe] text-[#4c1d95]',
    swatchClass: 'bg-[#ddd6fe]',
  },
};

export const TAG_COLOR_OPTIONS: TagColor[] = [
  'slate',
  'yellow',
  'mint',
  'peach',
  'sky',
  'rose',
  'violet',
];
