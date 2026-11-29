import { useState } from 'react';
import { ExternalLink, Lock, RefreshCw, ScrollText } from 'lucide-react';
import { Link } from 'react-router';
import { routes } from '@/app/routes';
import { CourierCat } from '@/components/CourierCat';
import { EmptyState } from '@/components/EmptyState';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Button } from '@/components/ui/button';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select';
import { SegmentedControl } from '@/components/ui/segmented-control';
import { Skeleton } from '@/components/ui/skeleton';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { type AuditAction, type AuditTimeRange, useInfiniteAuditLogs } from '@/features/audit/api';
import { ACTION_META, LINK_ACTIONS } from '@/features/audit/audit-display';
import { AuditTimeline } from '@/features/audit/AuditTimeline';
import type { Role } from '@/features/auth/api';
import { ROLE_LABELS } from '@/features/auth/permissions';
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';

type HistoryWindow = Extract<AuditTimeRange, '30d' | '90d' | '180d'>;

interface LinkHistoryTabProps {
  orgId: number;
  orgName: string;
  orgRole: Role;
  code: string;
  auditAllowed: boolean;
}

export function LinkHistoryTab({
  orgId,
  orgName,
  orgRole,
  code,
  auditAllowed,
}: LinkHistoryTabProps) {
  const [historyRange, setHistoryRange] = useState<HistoryWindow>('30d');
  const [historyAction, setHistoryAction] = useState<AuditAction | ''>('');

  const historyQuery = useInfiniteAuditLogs(
    orgId,
    {
      range: historyRange,
      action: historyAction,
      targetType: 'link',
      targetId: code,
    },
    Boolean(code) && auditAllowed,
  );
  const historyEvents = historyQuery.data?.pages.flatMap((page) => page.items) ?? [];

  if (!auditAllowed) {
    return (
      <EmptyState
        icon={Lock}
        illustration={<CourierCat pose="shield" />}
        title="仅所有者与管理员可查看操作历史"
        description={`你在「${orgName}」的当前角色是 ${ROLE_LABELS[orgRole]}，无权查看该短链的审计操作轨迹。`}
      />
    );
  }

  const fullAuditParams = new URLSearchParams({
    target_type: 'link',
    target_id: code,
  });
  if (historyRange !== '30d') {
    fullAuditParams.set('range', historyRange);
  }
  if (historyAction) {
    fullAuditParams.set('action', historyAction);
  }
  const fullAuditHref = `${routes.orgAuditLogs(orgId)}?${fullAuditParams.toString()}`;

  return (
    <>
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-border-soft bg-paper-warm/50 px-3.5 py-2.5">
        <div className="flex flex-wrap items-center gap-2">
          <SegmentedControl<HistoryWindow>
            ariaLabel="操作历史时间范围"
            size="sm"
            value={historyRange}
            onChange={setHistoryRange}
            options={[
              { value: '30d', label: '近 30 天' },
              { value: '90d', label: '近 90 天' },
              { value: '180d', label: '近 180 天' },
            ]}
          />

          <Select
            value={historyAction}
            onValueChange={(next) => setHistoryAction(next as AuditAction | '')}
          >
            <SelectTrigger aria-label="筛选短链操作">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="">全部短链操作</SelectItem>
              {LINK_ACTIONS.map((act) => (
                <SelectItem key={act} value={act}>
                  {ACTION_META[act].label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>

        <div className="flex items-center gap-2">
          <Tooltip>
            <TooltipTrigger asChild>
              <Button
                variant="outline"
                size="sm"
                aria-label="刷新操作历史"
                disabled={historyQuery.isFetching}
                onClick={() => void historyQuery.refetch()}
                className="px-2.5"
              >
                <RefreshCw className={cn('size-3.5', historyQuery.isFetching && 'animate-spin')} />
              </Button>
            </TooltipTrigger>
            <TooltipContent>刷新操作历史</TooltipContent>
          </Tooltip>
          <Link
            to={fullAuditHref}
            className="inline-flex h-8 items-center gap-1.5 rounded-lg border-[1.25px] border-ink/85 bg-card px-3 text-xs font-medium text-ink transition-all hover:border-ink hover:bg-paper-warm"
          >
            在审计日志中查看
            <ExternalLink className="size-3" />
          </Link>
        </div>
      </div>

      {historyQuery.isError && (
        <ErrorAlert
          message={`加载操作历史失败：${getErrorMessage(historyQuery.error)}`}
          error={historyQuery.error}
          onRetry={() => void historyQuery.refetch()}
        />
      )}

      {historyQuery.isPending ? (
        <div className="space-y-2.5">
          <Skeleton className="h-[74px] w-full rounded-2xl" />
          <Skeleton className="h-[74px] w-full rounded-2xl" />
        </div>
      ) : !historyQuery.isError && historyEvents.length === 0 ? (
        <EmptyState
          icon={ScrollText}
          illustration={<CourierCat pose="empty" />}
          title="该时间窗内暂无操作记录"
          description="可尝试切换到近 90 天 / 近 180 天，或前往完整审计日志页自定义更早时间段。"
          action={
            historyAction ? (
              <Button variant="outline" onClick={() => setHistoryAction('')}>
                清除操作筛选
              </Button>
            ) : undefined
          }
        />
      ) : (
        <AuditTimeline
          orgId={orgId}
          events={historyEvents}
          hideTarget
          hasNextPage={historyQuery.hasNextPage}
          isFetchingNextPage={historyQuery.isFetchingNextPage}
          onLoadMore={() => void historyQuery.fetchNextPage()}
        />
      )}
    </>
  );
}
