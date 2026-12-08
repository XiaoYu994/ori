import { type FormEvent, useMemo, useState } from 'react';
import {
  ChevronDown,
  Download,
  Lock,
  RefreshCw,
  ScrollText,
  SlidersHorizontal,
} from 'lucide-react';
import { useSearchParams } from 'react-router';
import { toast } from 'sonner';
import { useCurrentOrg } from '@/app/org-context';
import { CourierCat } from '@/components/CourierCat';
import { EmptyState } from '@/components/EmptyState';
import { ErrorAlert } from '@/components/ErrorAlert';
import { PageHeader } from '@/components/PageHeader';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectLabel,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select';
import { Skeleton } from '@/components/ui/skeleton';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { useDomainsEnabled, useWebhooksEnabled } from '@/features/auth/api';
import { canReadAuditLogs, ROLE_LABELS } from '@/features/auth/permissions';
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import {
  MAX_AUDIT_META_VALUE_BYTES,
  MAX_AUDIT_RANGE_DAYS,
  MAX_AUDIT_REQUEST_ID_BYTES,
  MAX_AUDIT_TARGET_ID_BYTES,
} from '@/lib/constants';
import { utf8ByteLength } from '@/lib/form-helpers';
import { useDocumentTitle } from '@/lib/use-document-title';
import {
  type AuditAction,
  type AuditActorKind,
  type AuditLogsFilters,
  type AuditMetaFilterKey,
  type AuditTargetType,
  type AuditTimeRange,
  exportAuditLogsCSV,
  formatLocalDateInput,
  resolveAuditTimeWindow,
  useInfiniteAuditLogs,
} from './api';
import {
  ACTION_GROUPS,
  ACTION_META,
  ACTOR_KIND_LABELS,
  ACTOR_KINDS,
  isAuditAction,
  isAuditActorKind,
  isAuditMetaFilterKey,
  isAuditTargetType,
  isAuditTimeRange,
  META_FILTER_KEY_LABELS,
  META_FILTER_KEYS,
  TARGET_TYPE_LABELS,
  TARGET_TYPES,
} from './audit-display';
import { AuditTimeline } from './AuditTimeline';

function toDateInputValue(raw: string): string {
  if (!raw) return '';
  if (/^\d{4}-\d{2}-\d{2}$/.test(raw)) return raw;
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return '';
  return formatLocalDateInput(d);
}

function defaultCustomDates(): { from: string; to: string } {
  const now = new Date();
  const fromDate = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 30);
  return { from: formatLocalDateInput(fromDate), to: formatLocalDateInput(now) };
}

interface FilterValidationInput {
  range: AuditTimeRange;
  from: string;
  to: string;
  targetType: AuditTargetType | '';
  targetId: string;
  requestId: string;
  metaKey: string;
  metaValue: string;
}

function validateAuditFilters(input: FilterValidationInput): string | null {
  if (input.targetId && !input.targetType) {
    return '按目标 ID 筛选时须先选择目标类型';
  }
  if (utf8ByteLength(input.targetId) > MAX_AUDIT_TARGET_ID_BYTES) {
    return `目标 ID 不能超过 ${MAX_AUDIT_TARGET_ID_BYTES} 字节`;
  }
  if (utf8ByteLength(input.requestId) > MAX_AUDIT_REQUEST_ID_BYTES) {
    return `请求编号不能超过 ${MAX_AUDIT_REQUEST_ID_BYTES} 字节`;
  }
  if (Boolean(input.metaKey) !== Boolean(input.metaValue)) {
    return '元数据筛选必须同时填写元数据键和匹配值';
  }
  if (input.metaKey && !isAuditMetaFilterKey(input.metaKey)) {
    return '不支持的元数据检索键';
  }
  if (utf8ByteLength(input.metaValue) > MAX_AUDIT_META_VALUE_BYTES) {
    return `元数据值不能超过 ${MAX_AUDIT_META_VALUE_BYTES} 字节`;
  }
  if (input.range === 'custom') {
    const bounds = resolveAuditTimeWindow({
      range: 'custom',
      from: input.from,
      to: input.to,
    });
    if ((input.from && !bounds.from) || (input.to && !bounds.to)) {
      return '自定义起止时间格式无效';
    }
    const fromMs = bounds.from ? Date.parse(bounds.from) : NaN;
    const toMs = bounds.to ? Date.parse(bounds.to) : NaN;
    if (!Number.isNaN(fromMs) && !Number.isNaN(toMs) && fromMs > toMs) {
      return '开始日期不能晚于结束日期';
    }
    const spanEndMs = Number.isNaN(toMs) ? Date.now() : toMs;
    const spanStartMs = Number.isNaN(fromMs) ? spanEndMs - 30 * 86_400_000 : fromMs;
    if (spanEndMs - spanStartMs > MAX_AUDIT_RANGE_DAYS * 86_400_000) {
      return `单次查询时间跨度不能超过 ${MAX_AUDIT_RANGE_DAYS} 天`;
    }
  }
  return null;
}

export function AuditLogsPage() {
  const { org } = useCurrentOrg();
  const [searchParams, setSearchParams] = useSearchParams();
  const allowed = canReadAuditLogs(org.role);
  const webhooksEnabled = useWebhooksEnabled(allowed);
  const domainsEnabled = useDomainsEnabled(allowed);
  const visibleActionGroups = useMemo(
    () =>
      ACTION_GROUPS.filter(
        (g) =>
          (webhooksEnabled || g.label !== 'Webhooks') &&
          (domainsEnabled || g.label !== '自定义域名'),
      ),
    [webhooksEnabled, domainsEnabled],
  );

  useDocumentTitle(`审计日志 · ${org.name}`);

  const rawRange = searchParams.get('range');
  const rangeFilter: AuditTimeRange = isAuditTimeRange(rawRange) ? rawRange : '30d';
  const urlFrom = rangeFilter === 'custom' ? (searchParams.get('from') ?? '') : '';
  const urlTo = rangeFilter === 'custom' ? (searchParams.get('to') ?? '') : '';

  const rawAction = searchParams.get('action');
  const actionFilter: AuditAction | '' = isAuditAction(rawAction) ? rawAction : '';

  const rawActorKind = searchParams.get('actor_kind');
  const actorKindFilter: AuditActorKind | '' = isAuditActorKind(rawActorKind) ? rawActorKind : '';

  const rawTargetType = searchParams.get('target_type');
  const targetTypeFilter: AuditTargetType | '' = isAuditTargetType(rawTargetType)
    ? rawTargetType
    : '';
  const targetIdFilter = searchParams.get('target_id') ?? '';
  const requestIdFilter = searchParams.get('request_id') ?? '';
  const rawMetaKey = searchParams.get('meta_key') ?? '';
  const metaKeyFilter: AuditMetaFilterKey | '' = isAuditMetaFilterKey(rawMetaKey) ? rawMetaKey : '';
  const metaValueFilter = searchParams.get('meta_value') ?? '';

  const [prevUrlFrom, setPrevUrlFrom] = useState(urlFrom);
  const [prevUrlTo, setPrevUrlTo] = useState(urlTo);
  const [prevUrlTargetId, setPrevUrlTargetId] = useState(targetIdFilter);
  const [prevUrlRequestId, setPrevUrlRequestId] = useState(requestIdFilter);
  const [prevUrlMetaKey, setPrevUrlMetaKey] = useState(metaKeyFilter);
  const [prevUrlMetaValue, setPrevUrlMetaValue] = useState(metaValueFilter);
  const [fromDraft, setFromDraft] = useState(() => toDateInputValue(urlFrom));
  const [toDraft, setToDraft] = useState(() => toDateInputValue(urlTo));
  const [targetIdDraft, setTargetIdDraft] = useState(targetIdFilter);
  const [requestIdDraft, setRequestIdDraft] = useState(requestIdFilter);
  const [metaKeyDraft, setMetaKeyDraft] = useState<AuditMetaFilterKey | ''>(metaKeyFilter);
  const [metaValueDraft, setMetaValueDraft] = useState(metaValueFilter);
  const [draftError, setDraftError] = useState<string | null>(null);
  const hasUrlAdvanced = Boolean(
    targetIdFilter || requestIdFilter || metaKeyFilter || metaValueFilter || rawMetaKey,
  );
  const [prevHasUrlAdvanced, setPrevHasUrlAdvanced] = useState(hasUrlAdvanced);
  const [advancedExpanded, setAdvancedExpanded] = useState(hasUrlAdvanced);

  if (prevHasUrlAdvanced !== hasUrlAdvanced) {
    setPrevHasUrlAdvanced(hasUrlAdvanced);
    if (hasUrlAdvanced) {
      setAdvancedExpanded(true);
    }
  }

  if (prevUrlFrom !== urlFrom) {
    setPrevUrlFrom(urlFrom);
    setFromDraft(toDateInputValue(urlFrom));
  }
  if (prevUrlTo !== urlTo) {
    setPrevUrlTo(urlTo);
    setToDraft(toDateInputValue(urlTo));
  }
  if (prevUrlTargetId !== targetIdFilter) {
    setPrevUrlTargetId(targetIdFilter);
    setTargetIdDraft(targetIdFilter);
  }
  if (prevUrlRequestId !== requestIdFilter) {
    setPrevUrlRequestId(requestIdFilter);
    setRequestIdDraft(requestIdFilter);
  }
  if (prevUrlMetaKey !== metaKeyFilter) {
    setPrevUrlMetaKey(metaKeyFilter);
    setMetaKeyDraft(metaKeyFilter);
  }
  if (prevUrlMetaValue !== metaValueFilter) {
    setPrevUrlMetaValue(metaValueFilter);
    setMetaValueDraft(metaValueFilter);
  }

  const urlValidationError = useMemo(
    () =>
      validateAuditFilters({
        range: rangeFilter,
        from: urlFrom,
        to: urlTo,
        targetType: targetTypeFilter,
        targetId: targetIdFilter,
        requestId: requestIdFilter,
        metaKey: rawMetaKey,
        metaValue: metaValueFilter,
      }),
    [
      rangeFilter,
      urlFrom,
      urlTo,
      targetTypeFilter,
      targetIdFilter,
      requestIdFilter,
      rawMetaKey,
      metaValueFilter,
    ],
  );

  const activeFilters: AuditLogsFilters = useMemo(
    () => ({
      range: rangeFilter,
      from: urlFrom || undefined,
      to: urlTo || undefined,
      action: actionFilter,
      actorKind: actorKindFilter,
      targetType: targetTypeFilter,
      targetId: targetIdFilter || undefined,
      requestId: requestIdFilter || undefined,
      metaKey: metaKeyFilter,
      metaValue: metaValueFilter || undefined,
    }),
    [
      rangeFilter,
      urlFrom,
      urlTo,
      actionFilter,
      actorKindFilter,
      targetTypeFilter,
      targetIdFilter,
      requestIdFilter,
      metaKeyFilter,
      metaValueFilter,
    ],
  );

  const logsQuery = useInfiniteAuditLogs(org.id, activeFilters, allowed && !urlValidationError);
  const [exporting, setExporting] = useState(false);

  async function handleExportCSV() {
    if (exporting || urlValidationError) return;
    setExporting(true);
    try {
      const filename = await exportAuditLogsCSV(org.id, activeFilters);
      toast.success(`已开始下载 ${filename}`);
    } catch (err) {
      toast.error(getErrorMessage(err));
    } finally {
      setExporting(false);
    }
  }

  const events = useMemo(
    () => logsQuery.data?.pages.flatMap((page) => page.items) ?? [],
    [logsQuery.data],
  );

  const activeAdvancedCount =
    (targetIdFilter ? 1 : 0) +
    (requestIdFilter ? 1 : 0) +
    (metaKeyFilter || metaValueFilter || rawMetaKey ? 1 : 0);

  const hasUnappliedDateDraft =
    rangeFilter === 'custom' &&
    (fromDraft.trim() !== toDateInputValue(urlFrom) || toDraft.trim() !== toDateInputValue(urlTo));
  const hasUnappliedAdvancedDraft =
    targetIdDraft.trim() !== targetIdFilter ||
    requestIdDraft.trim() !== requestIdFilter ||
    metaKeyDraft !== metaKeyFilter ||
    metaValueDraft.trim() !== metaValueFilter;
  const hasUnappliedDraft = hasUnappliedDateDraft || hasUnappliedAdvancedDraft;
  const advancedOpen = advancedExpanded;

  const hasAnyFilter = Boolean(
    rangeFilter !== '30d' ||
    actionFilter ||
    actorKindFilter ||
    targetTypeFilter ||
    targetIdFilter ||
    requestIdFilter ||
    metaKeyFilter ||
    metaValueFilter ||
    rawMetaKey,
  );

  function updateSearchParams(mutate: (next: URLSearchParams) => void) {
    setSearchParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        mutate(next);
        return next;
      },
      { replace: true },
    );
  }

  function handleActionFilterChange(nextAction: AuditAction | '') {
    updateSearchParams((next) => {
      if (nextAction) next.set('action', nextAction);
      else next.delete('action');
    });
  }

  function handleActorKindChange(nextKind: AuditActorKind | '') {
    updateSearchParams((next) => {
      if (nextKind) next.set('actor_kind', nextKind);
      else next.delete('actor_kind');
    });
  }

  function handleRangeChange(nextRange: AuditTimeRange) {
    setDraftError(null);
    updateSearchParams((next) => {
      if (nextRange === '30d') {
        next.delete('range');
        next.delete('from');
        next.delete('to');
      } else if (nextRange === 'custom') {
        next.set('range', 'custom');
        const fallback = defaultCustomDates();
        const nextFrom = fromDraft.trim() || fallback.from;
        const nextTo = toDraft.trim() || fallback.to;
        next.set('from', nextFrom);
        next.set('to', nextTo);
      } else {
        next.set('range', nextRange);
        next.delete('from');
        next.delete('to');
      }
    });
  }

  function handleTargetTypeChange(nextType: AuditTargetType | '') {
    setDraftError(null);
    updateSearchParams((next) => {
      if (nextType) {
        next.set('target_type', nextType);
        const trimmedId = targetIdDraft.trim();
        if (trimmedId) next.set('target_id', trimmedId);
        else next.delete('target_id');
      } else {
        next.delete('target_type');
        next.delete('target_id');
      }
    });
  }

  function handleApplyFilters(e: FormEvent) {
    e.preventDefault();
    const nextFrom = rangeFilter === 'custom' ? fromDraft.trim() : '';
    const nextTo = rangeFilter === 'custom' ? toDraft.trim() : '';
    const nextTargetId = targetIdDraft.trim();
    const nextRequestId = requestIdDraft.trim();
    const nextMetaKey = metaKeyDraft;
    const nextMetaValue = metaValueDraft.trim();

    const err = validateAuditFilters({
      range: rangeFilter,
      from: nextFrom,
      to: nextTo,
      targetType: targetTypeFilter,
      targetId: nextTargetId,
      requestId: nextRequestId,
      metaKey: nextMetaKey,
      metaValue: nextMetaValue,
    });
    if (err) {
      setDraftError(err);
      return;
    }
    setDraftError(null);
    updateSearchParams((next) => {
      if (rangeFilter === 'custom') {
        if (nextFrom) next.set('from', nextFrom);
        else next.delete('from');
        if (nextTo) next.set('to', nextTo);
        else next.delete('to');
      }
      if (targetTypeFilter && nextTargetId) next.set('target_id', nextTargetId);
      else next.delete('target_id');
      if (nextRequestId) next.set('request_id', nextRequestId);
      else next.delete('request_id');
      if (nextMetaKey && nextMetaValue) {
        next.set('meta_key', nextMetaKey);
        next.set('meta_value', nextMetaValue);
      } else {
        next.delete('meta_key');
        next.delete('meta_value');
      }
    });
  }

  function handleResetFilters() {
    setDraftError(null);
    setFromDraft('');
    setToDraft('');
    setTargetIdDraft('');
    setRequestIdDraft('');
    setMetaKeyDraft('');
    setMetaValueDraft('');
    setAdvancedExpanded(false);
    setSearchParams({}, { replace: true });
  }

  if (!allowed) {
    return (
      <div className="space-y-6">
        <PageHeader title="审计日志" />
        <EmptyState
          icon={Lock}
          illustration={<CourierCat pose="shield" />}
          title="仅所有者与管理员可查看审计日志"
          description={`你在「${org.name}」的当前角色是 ${ROLE_LABELS[org.role]}，无权查看组织审计日志。`}
        />
      </div>
    );
  }

  const shownValidationError = draftError ?? urlValidationError;

  return (
    <div className="space-y-6">
      <PageHeader
        title="审计日志"
        actions={
          <div className="flex items-center gap-2">
            <Button
              variant="outline"
              size="sm"
              disabled={exporting || Boolean(urlValidationError)}
              onClick={() => void handleExportCSV()}
            >
              <Download className="size-3.5" />
              {exporting ? '导出中...' : '导出 CSV'}
            </Button>
            <Tooltip>
              <TooltipTrigger asChild>
                <Button
                  variant="outline"
                  size="sm"
                  aria-label="刷新审计日志"
                  disabled={logsQuery.isFetching || Boolean(urlValidationError)}
                  onClick={() => void logsQuery.refetch()}
                  className="px-2.5"
                >
                  <RefreshCw className={cn('size-3.5', logsQuery.isFetching && 'animate-spin')} />
                </Button>
              </TooltipTrigger>
              <TooltipContent>刷新审计日志</TooltipContent>
            </Tooltip>
          </div>
        }
      />

      <form
        noValidate
        onSubmit={handleApplyFilters}
        className="space-y-3 rounded-xl border border-border-soft bg-paper-warm/50 px-3.5 py-3"
      >
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex flex-wrap items-center gap-2">
            <Select
              name="range"
              value={rangeFilter}
              onValueChange={(next) => handleRangeChange(next as AuditTimeRange)}
            >
              <SelectTrigger id="audit-range-filter" aria-label="时间范围">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="7d">近 7 天</SelectItem>
                <SelectItem value="30d">近 30 天（默认）</SelectItem>
                <SelectItem value="90d">近 90 天</SelectItem>
                <SelectItem value="180d">近 180 天</SelectItem>
                <SelectItem value="custom">自定义时间段</SelectItem>
              </SelectContent>
            </Select>

            {rangeFilter === 'custom' && (
              <div className="flex flex-wrap items-center gap-1.5">
                <Input
                  type="date"
                  aria-label="起始日期"
                  className="h-9 w-auto text-xs"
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
                  className="h-9 w-auto text-xs"
                  value={toDraft}
                  onChange={(e) => {
                    setToDraft(e.target.value);
                    setDraftError(null);
                  }}
                />
              </div>
            )}

            <Select
              name="action"
              value={actionFilter}
              onValueChange={(next) => handleActionFilterChange(next as AuditAction | '')}
            >
              <SelectTrigger id="audit-action-filter" aria-label="按操作筛选">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="">全部操作</SelectItem>
                {visibleActionGroups.map((group) => (
                  <SelectGroup key={group.label}>
                    <SelectLabel>{group.label}</SelectLabel>
                    {group.actions.map((act) => (
                      <SelectItem key={act} value={act}>
                        {ACTION_META[act].label}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                ))}
              </SelectContent>
            </Select>

            <Select
              name="actor_kind"
              value={actorKindFilter}
              onValueChange={(next) => handleActorKindChange(next as AuditActorKind | '')}
            >
              <SelectTrigger id="audit-actor-kind-filter" aria-label="执行者类型">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="">全部执行者</SelectItem>
                {ACTOR_KINDS.map((ak) => (
                  <SelectItem key={ak} value={ak}>
                    {ACTOR_KIND_LABELS[ak]}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>

            <Select
              name="target_type"
              value={targetTypeFilter}
              onValueChange={(next) => handleTargetTypeChange(next as AuditTargetType | '')}
            >
              <SelectTrigger id="audit-target-type-filter" aria-label="目标类型">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="">全部对象类型</SelectItem>
                {TARGET_TYPES.map((tt) => (
                  <SelectItem key={tt} value={tt}>
                    {TARGET_TYPE_LABELS[tt]}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            {!advancedOpen && (rangeFilter === 'custom' || hasUnappliedDraft) && (
              <Button
                type="submit"
                size="sm"
                variant={hasUnappliedDraft ? 'highlight' : 'secondary'}
              >
                应用筛选
              </Button>
            )}

            <Button
              type="button"
              variant="outline"
              size="sm"
              aria-expanded={advancedOpen}
              onClick={() => setAdvancedExpanded((prev) => !prev)}
              className={cn((advancedOpen || activeAdvancedCount > 0) && 'border-ink bg-card')}
            >
              <SlidersHorizontal className="size-3.5" />
              高级筛选
              {activeAdvancedCount > 0 && (
                <span className="rounded-full bg-hl-yellow px-1.5 text-xs font-bold tabular-nums text-ink">
                  {activeAdvancedCount}
                </span>
              )}
              <ChevronDown
                className={cn(
                  'size-3.5 text-ink-secondary transition-transform',
                  advancedOpen && 'rotate-180',
                )}
              />
            </Button>

            {(hasAnyFilter || hasUnappliedDraft || draftError) && (
              <Button type="button" variant="ghost" size="sm" onClick={handleResetFilters}>
                重置筛选
              </Button>
            )}
          </div>
        </div>

        {advancedOpen && (
          <div className="flex flex-wrap items-center gap-2 border-t border-dashed border-ink/20 pt-3">
            <Input
              aria-label="目标 ID"
              placeholder={targetTypeFilter ? '目标 ID（如 AbC12345）' : '先选对象类型再填目标 ID'}
              className="h-9 w-44 text-xs"
              value={targetIdDraft}
              onChange={(e) => {
                setTargetIdDraft(e.target.value);
                setDraftError(null);
              }}
            />

            <Input
              aria-label="请求编号"
              placeholder="请求编号 / job:ID"
              className="h-9 w-44 text-xs"
              value={requestIdDraft}
              onChange={(e) => {
                setRequestIdDraft(e.target.value);
                setDraftError(null);
              }}
            />

            <Select
              name="meta_key"
              value={metaKeyDraft}
              onValueChange={(next) => {
                setMetaKeyDraft(next as AuditMetaFilterKey | '');
                setDraftError(null);
              }}
            >
              <SelectTrigger id="audit-meta-key-filter" aria-label="元数据键">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="">元数据键（可选）</SelectItem>
                {META_FILTER_KEYS.map((mk) => (
                  <SelectItem key={mk} value={mk}>
                    {META_FILTER_KEY_LABELS[mk]}（{mk}）
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>

            <Input
              aria-label="元数据值"
              placeholder="元数据精确值"
              className="h-9 w-56 text-xs"
              value={metaValueDraft}
              onChange={(e) => {
                setMetaValueDraft(e.target.value);
                setDraftError(null);
              }}
            />

            <Button type="submit" size="sm" variant={hasUnappliedDraft ? 'highlight' : 'secondary'}>
              应用筛选
            </Button>
          </div>
        )}

        {hasUnappliedDraft && !shownValidationError && (
          <p className="text-xs font-medium text-ink-secondary">
            当前存在未应用的筛选修改，请点击「应用筛选」或按 Enter 生效。
          </p>
        )}

        {shownValidationError && (
          <p role="alert" className="text-xs font-medium text-stamp-red">
            {shownValidationError}
          </p>
        )}
      </form>

      {logsQuery.isError && !urlValidationError && (
        <ErrorAlert
          message={`加载审计日志失败：${getErrorMessage(logsQuery.error)}`}
          error={logsQuery.error}
          onRetry={() => void logsQuery.refetch()}
        />
      )}

      {!urlValidationError && logsQuery.isPending ? (
        <div className="space-y-2.5">
          <Skeleton className="h-[78px] w-full rounded-2xl" />
          <Skeleton className="h-[78px] w-full rounded-2xl" />
          <Skeleton className="h-[78px] w-full rounded-2xl" />
        </div>
      ) : !urlValidationError && !logsQuery.isError && events.length === 0 ? (
        <EmptyState
          icon={ScrollText}
          illustration={<CourierCat pose="empty" />}
          title={hasAnyFilter ? '当前筛选下没有匹配的审计记录' : '近 30 天暂无审计日志'}
          description={
            hasAnyFilter
              ? '尝试扩大时间范围或重置筛选条件查看该组织的其他变更记录。'
              : '当成员创建或修改短链、邀请成员、创建密钥或触发风控封禁时，这里会按时间倒序展示轨迹。'
          }
          action={
            hasAnyFilter ? (
              <Button variant="outline" onClick={handleResetFilters}>
                重置筛选
              </Button>
            ) : undefined
          }
        />
      ) : !urlValidationError ? (
        <AuditTimeline
          orgId={org.id}
          events={events}
          hasNextPage={logsQuery.hasNextPage}
          isFetchingNextPage={logsQuery.isFetchingNextPage}
          onLoadMore={() => void logsQuery.fetchNextPage()}
        />
      ) : null}
    </div>
  );
}
