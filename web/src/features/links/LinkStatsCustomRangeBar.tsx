import { type FormEvent, useState } from 'react';
import { CalendarRange, Info } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { MAX_STATS_RANGE_DAYS } from '@/lib/constants';
import { type StatsCustomWindow, validateCustomStatsWindow } from './api';

interface LinkStatsCustomRangeBarProps {
  window: StatsCustomWindow;
  urlError: string | null;
  onApply: (next: StatsCustomWindow) => void;
}

export function LinkStatsCustomRangeBar({
  window,
  urlError,
  onApply,
}: LinkStatsCustomRangeBarProps) {
  const [prevFrom, setPrevFrom] = useState(window.from);
  const [prevTo, setPrevTo] = useState(window.to);
  const [fromDraft, setFromDraft] = useState(window.from);
  const [toDraft, setToDraft] = useState(window.to);
  const [draftError, setDraftError] = useState<string | null>(null);

  if (prevFrom !== window.from) {
    setPrevFrom(window.from);
    setFromDraft(window.from);
    setDraftError(null);
  }
  if (prevTo !== window.to) {
    setPrevTo(window.to);
    setToDraft(window.to);
    setDraftError(null);
  }

  function handleSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const candidate: StatsCustomWindow = { from: fromDraft, to: toDraft };
    const err = validateCustomStatsWindow(candidate);
    if (err) {
      setDraftError(err);
      return;
    }
    setDraftError(null);
    onApply(candidate);
  }

  const activeError = draftError ?? urlError;

  return (
    <form
      noValidate
      onSubmit={handleSubmit}
      className="space-y-2 rounded-xl border-[1.25px] border-ink/75 bg-paper-warm/50 px-3.5 py-2.5"
    >
      <div className="flex flex-wrap items-center gap-2">
        <span className="inline-flex items-center gap-1.5 text-xs font-medium text-ink">
          <CalendarRange className="size-3.5 text-ink-secondary" />
          自定义日期
          <Tooltip>
            <TooltipTrigger asChild>
              <button
                type="button"
                aria-label="自定义日期口径说明"
                className="inline-flex cursor-help text-ink-secondary hover:text-ink"
              >
                <Info className="size-3.5" />
              </button>
            </TooltipTrigger>
            <TooltipContent>
              按 UTC 自然日统计；支持单日或最长 {MAX_STATS_RANGE_DAYS} 天区间，统计明细默认保留近{' '}
              {MAX_STATS_RANGE_DAYS} 天。
            </TooltipContent>
          </Tooltip>
        </span>

        <div className="flex flex-wrap items-center gap-1.5">
          <Input
            type="date"
            aria-label="起始日期"
            className="h-8 w-auto text-xs tabular-nums"
            value={fromDraft}
            onChange={(e) => {
              setFromDraft(e.target.value);
              setDraftError(null);
            }}
          />
          <span className="text-xs text-muted-foreground">至</span>
          <Input
            type="date"
            aria-label="结束日期"
            className="h-8 w-auto text-xs tabular-nums"
            value={toDraft}
            onChange={(e) => {
              setToDraft(e.target.value);
              setDraftError(null);
            }}
          />
        </div>

        <Button type="submit" size="sm" variant="highlight" className="h-8 px-3 text-xs">
          应用
        </Button>
      </div>

      {activeError && (
        <p role="alert" className="text-xs font-medium text-stamp-red">
          {activeError}
        </p>
      )}
    </form>
  );
}
