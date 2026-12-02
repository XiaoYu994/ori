import { useInfiniteQuery } from '@tanstack/react-query';
import { apiDownloadFile, apiRequest } from '@/lib/api-client';
import { DEFAULT_AUDIT_LOGS_PAGE_SIZE } from '@/lib/constants';
import { ENDPOINTS } from '@/lib/endpoints';
import type { components } from '@/lib/openapi.generated';

export type AuditActorKind = components['schemas']['AuditLogResponse']['actor_kind'];
export type AuditAction = components['schemas']['AuditAction'];
export type AuditTargetType = components['schemas']['AuditTargetType'];
export type AuditMetaFilterKey = components['schemas']['AuditMetaFilterKey'];
export type AuditEvent = components['schemas']['AuditLogResponse'];
export type ListAuditLogsResponse = components['schemas']['ListAuditLogsResponse'];

export type AuditTimeRange = '7d' | '30d' | '90d' | '180d' | 'custom';

export interface AuditLogsFilters {
  range: AuditTimeRange;
  from?: string;
  to?: string;
  action?: AuditAction | '';
  actorKind?: AuditActorKind | '';
  targetType?: AuditTargetType | '';
  targetId?: string;
  requestId?: string;
  metaKey?: AuditMetaFilterKey | '';
  metaValue?: string;
}

const PRESET_DAYS: Record<Exclude<AuditTimeRange, '30d' | 'custom'>, number> = {
  '7d': 7,
  '90d': 90,
  '180d': 180,
};

export function formatLocalDateInput(d: Date): string {
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}

function toRFC3339Bound(raw: string | undefined, endOfDay: boolean): string | undefined {
  const trimmed = raw?.trim();
  if (!trimmed) return undefined;
  const dateMatch = /^(\d{4})-(\d{2})-(\d{2})$/.exec(trimmed);
  if (dateMatch) {
    const year = Number(dateMatch[1]);
    const month = Number(dateMatch[2]);
    const day = Number(dateMatch[3]);
    const d = endOfDay
      ? new Date(year, month - 1, day, 23, 59, 59, 999)
      : new Date(year, month - 1, day, 0, 0, 0, 0);
    if (d.getFullYear() !== year || d.getMonth() !== month - 1 || d.getDate() !== day) {
      return undefined;
    }
    return Number.isNaN(d.getTime()) ? undefined : d.toISOString();
  }
  const d = new Date(trimmed);
  return Number.isNaN(d.getTime()) ? undefined : d.toISOString();
}

export function resolveAuditTimeWindow(
  filters: Pick<AuditLogsFilters, 'range' | 'from' | 'to'>,
  now: Date = new Date(),
): { from?: string; to?: string } {
  const range = filters.range || '30d';
  if (range === '30d') {
    return {};
  }
  if (range === 'custom') {
    return {
      from: toRFC3339Bound(filters.from, false),
      to: toRFC3339Bound(filters.to, true),
    };
  }
  const days = PRESET_DAYS[range];
  const from = new Date(
    Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() - days, 0, 0, 0, 0),
  ).toISOString();
  return { from };
}

function normalizeAuditListKey(filters: AuditLogsFilters) {
  const range = filters.range || '30d';
  const targetType = filters.targetType || '';
  const metaKey = filters.metaKey && filters.metaValue ? filters.metaKey : '';
  const metaValue = filters.metaKey && filters.metaValue ? filters.metaValue : '';
  return {
    range,
    from: range === 'custom' ? filters.from || '' : '',
    to: range === 'custom' ? filters.to || '' : '',
    action: filters.action || '',
    actorKind: filters.actorKind || '',
    targetType,
    targetId: targetType ? filters.targetId || '' : '',
    requestId: filters.requestId || '',
    metaKey,
    metaValue,
  } as const;
}

export const auditKeys = {
  all: (orgId: number) => ['orgs', orgId, 'audit-logs'] as const,
  list: (orgId: number, filters: AuditLogsFilters) =>
    ['orgs', orgId, 'audit-logs', 'list', normalizeAuditListKey(filters)] as const,
};

export function buildAuditLogsQueryParams(
  params: AuditLogsFilters & { limit?: number; cursor?: string },
): URLSearchParams {
  const q = new URLSearchParams();
  if (params.limit) q.set('limit', String(params.limit));
  if (params.action) q.set('action', params.action);
  if (params.actorKind) q.set('actor_kind', params.actorKind);
  const windowBounds = resolveAuditTimeWindow(params);
  if (windowBounds.from) q.set('from', windowBounds.from);
  if (windowBounds.to) q.set('to', windowBounds.to);
  if (params.targetType) {
    q.set('target_type', params.targetType);
    if (params.targetId) q.set('target_id', params.targetId);
  }
  if (params.requestId) q.set('request_id', params.requestId);
  if (params.metaKey && params.metaValue) {
    q.set('meta_key', params.metaKey);
    q.set('meta_value', params.metaValue);
  }
  if (params.cursor) q.set('cursor', params.cursor);
  return q;
}

export function fetchAuditLogs(
  orgId: number,
  params: AuditLogsFilters & { limit?: number; cursor?: string },
  signal?: AbortSignal,
): Promise<ListAuditLogsResponse> {
  const q = buildAuditLogsQueryParams(params);
  const suffix = q.toString() ? `?${q.toString()}` : '';
  return apiRequest<ListAuditLogsResponse>(`${ENDPOINTS.auditLogs.list}${suffix}`, {
    orgId,
    signal,
  });
}

export function exportAuditLogsCSV(
  orgId: number,
  filters: AuditLogsFilters,
  signal?: AbortSignal,
): Promise<string> {
  const q = buildAuditLogsQueryParams(filters);
  const suffix = q.toString() ? `?${q.toString()}` : '';
  return apiDownloadFile(`${ENDPOINTS.auditLogs.export}${suffix}`, 'audit-logs.csv', {
    orgId,
    signal,
  });
}

export function useInfiniteAuditLogs(orgId: number, filters: AuditLogsFilters, enabled = true) {
  return useInfiniteQuery({
    queryKey: auditKeys.list(orgId, filters),
    initialPageParam: undefined as string | undefined,
    enabled,
    staleTime: 0,
    queryFn: ({ pageParam, signal }) =>
      fetchAuditLogs(
        orgId,
        { ...filters, limit: DEFAULT_AUDIT_LOGS_PAGE_SIZE, cursor: pageParam },
        signal,
      ),
    getNextPageParam: (lastPage) => lastPage.next_cursor,
  });
}
