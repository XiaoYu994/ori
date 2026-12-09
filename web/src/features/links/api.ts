import { useCallback } from 'react';
import {
  type InfiniteData,
  type QueryKey,
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
} from '@tanstack/react-query';
import { auditKeys } from '@/features/audit/api';
import { authKeys } from '@/features/auth/api';
import { domainKeys } from '@/features/domains/api';
import { apiDownloadFile, apiRequest } from '@/lib/api-client';
import { DEFAULT_LINKS_PAGE_SIZE, MAX_STATS_RANGE_DAYS } from '@/lib/constants';
import { ENDPOINTS } from '@/lib/endpoints';
import { useEventStreamStatus } from '@/lib/event-source';
import type { components } from '@/lib/openapi.generated';

export type LinkStatus = 'active' | 'disabled' | 'expired' | 'banned';
export type LinkStatusFilter = '' | LinkStatus;
export type LinkSort = 'id' | 'clicks' | 'clicks_today' | 'unique_visitors';
export type TagColor = 'slate' | 'yellow' | 'mint' | 'peach' | 'sky' | 'rose' | 'violet';
export type TagMatchMode = 'all' | 'any';
export type StatsGranularity = 'day' | 'hour';
export type StatsPresetRange = '24h' | '7d' | '30d' | '90d';
export type StatsRange = StatsPresetRange | 'custom';

export interface StatsCustomWindow {
  // UTC 自然日起止日期（YYYY-MM-DD，闭区间）。
  from: string;
  to: string;
}
export type BulkLinkAction = components['schemas']['BulkLinkAction'];
export type BulkLinkActionRequest = components['schemas']['BulkLinkActionRequest'];
export type BulkLinkActionResponse = components['schemas']['BulkLinkActionResponse'];
export type ImportJob = components['schemas']['ImportJobResponse'];
export type ListImportJobsResponse = components['schemas']['ListImportJobsResponse'];
export type ImportJobError = components['schemas']['ImportJobErrorResponse'];
export type ListImportJobErrorsResponse = components['schemas']['ListImportJobErrorsResponse'];

export interface LinkCreator {
  id: number;
  name?: string;
  email?: string;
}

export interface LinkTag {
  id: number;
  name: string;
  color: TagColor;
}

export interface Tag {
  id: number;
  name: string;
  color: TagColor;
  link_count: number;
  created_at: string;
  updated_at: string;
}

export interface AdminLink {
  code: string;
  domain_id?: number;
  domain_host?: string;
  short_path?: string;
  url: string;
  title?: string;
  version?: number;
  status: LinkStatus;
  expires_at?: string;
  disabled_at?: string;
  deleted_at?: string;
  banned_at?: string;
  ban_reason?: string;
  created_at: string;
  created_by?: LinkCreator;
  tags?: LinkTag[];
  clicks?: number;
  clicks_today?: number;
  unique_visitors?: number;
  last_clicked_at?: string;
}

export interface ListLinksResponse {
  items: AdminLink[];
  next_cursor?: string;
}

export interface CreateLinkInput {
  url: string;
  code?: string;
  domain_id?: number;
  title?: string;
  expires_at?: string | null;
  tag_ids?: number[];
  idempotencyKey?: string;
}

export function linkCompositeKey(code: string, domainId?: number): string {
  return `${domainId ?? 0}:${code}`;
}

export type LinkRefInput = string | { code: string; domainId?: number };

function normalizeLinkRef(input: LinkRefInput): { code: string; domainId?: number } {
  return typeof input === 'string' ? { code: input } : input;
}

function sameLinkTarget(item: AdminLink, code: string, domainId?: number): boolean {
  if (item.code !== code) return false;
  return domainId === undefined || (item.domain_id ?? 0) === domainId;
}

export interface UpdateLinkInput {
  url?: string;
  title?: string;
  expires_at?: string | null;
  disabled?: boolean;
  tag_ids?: number[];
  expected_version?: number;
}

export interface LinkStats {
  code: string;
  granularity: StatsGranularity;
  total_clicks: number;
  last_clicked_at?: string;
  range_clicks: number;
  range_bot_clicks: number;
  from: string;
  to: string;
  clicks?: Array<{ day: string; clicks: number; bot_clicks: number }>;
  hourly_clicks?: Array<{ hour: string; clicks: number; bot_clicks: number }>;
  referrers: Array<{ referrer: string; clicks: number }>;
  countries: Array<{ country: string; clicks: number }>;
  devices: Array<{ device: string; clicks: number }>;
  os: Array<{ os: string; clicks: number }>;
  browsers: Array<{ browser: string; clicks: number }>;
  triggers: Array<{ trigger: string; clicks: number }>;
  daily_visitors: Array<{ day: string; visitors: number }>;
  unique_visitors: number;
}

type InfiniteLinksData = InfiniteData<ListLinksResponse, string | undefined>;

export const tagKeys = {
  all: (orgId: number) => ['orgs', orgId, 'tags'] as const,
};

export const linkKeys = {
  all: (orgId: number) => ['orgs', orgId, 'links'] as const,
  listRoot: (orgId: number, scope?: 'active' | 'trashed') =>
    scope
      ? (['orgs', orgId, 'links', 'list', scope] as const)
      : (['orgs', orgId, 'links', 'list'] as const),
  list: (
    orgId: number,
    sort: LinkSort,
    status: LinkStatusFilter,
    q: string,
    trashed = false,
    tagIds: number[] = [],
    tagMode: TagMatchMode = 'all',
    domainId?: number,
  ) =>
    [
      'orgs',
      orgId,
      'links',
      'list',
      trashed ? 'trashed' : 'active',
      sort,
      status,
      q,
      tagIds.join(','),
      tagMode,
      domainId ?? 'all',
    ] as const,
  detail: (orgId: number, code: string, domainId?: number) =>
    domainId !== undefined
      ? (['orgs', orgId, 'links', 'detail', code, domainId] as const)
      : (['orgs', orgId, 'links', 'detail', code] as const),
  stats: (
    orgId: number,
    code: string,
    range: StatsRange,
    custom?: StatsCustomWindow,
    domainId?: number,
  ) =>
    domainId !== undefined
      ? ([
          'orgs',
          orgId,
          'links',
          'stats',
          code,
          range === 'custom' ? 'custom' : range,
          ...(range === 'custom' ? [custom?.from ?? '', custom?.to ?? ''] : []),
          domainId,
        ] as const)
      : range === 'custom'
        ? ([
            'orgs',
            orgId,
            'links',
            'stats',
            code,
            'custom',
            custom?.from ?? '',
            custom?.to ?? '',
          ] as const)
        : (['orgs', orgId, 'links', 'stats', code, range] as const),
};

export const linkImportKeys = {
  all: (orgId: number) => ['orgs', orgId, 'link-imports'] as const,
  list: (orgId: number) => ['orgs', orgId, 'link-imports', 'list'] as const,
  errors: (orgId: number, jobId: number) =>
    ['orgs', orgId, 'link-imports', jobId, 'errors'] as const,
};

export function fetchTags(orgId: number, signal?: AbortSignal): Promise<Tag[]> {
  return apiRequest<{ items: Tag[] }>(ENDPOINTS.tags.listCreate, { orgId, signal }).then(
    (res) => res.items,
  );
}

export function useTags(orgId: number) {
  return useQuery({
    queryKey: tagKeys.all(orgId),
    queryFn: ({ signal }) => fetchTags(orgId, signal),
  });
}

export function useCreateTag(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({
      idempotencyKey,
      ...body
    }: {
      name: string;
      color?: TagColor;
      idempotencyKey?: string;
    }) =>
      apiRequest<Tag>(ENDPOINTS.tags.listCreate, {
        method: 'POST',
        orgId,
        body,
        idempotencyKey,
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: tagKeys.all(orgId) });
    },
  });
}

export function useUpdateTag(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({
      tagId,
      payload,
    }: {
      tagId: number;
      payload: { name?: string; color?: TagColor };
    }) =>
      apiRequest<Tag>(ENDPOINTS.tags.detail(tagId), {
        method: 'PATCH',
        orgId,
        body: payload,
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: tagKeys.all(orgId) });
      void queryClient.invalidateQueries({ queryKey: linkKeys.all(orgId) });
    },
  });
}

export function useDeleteTag(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (tagId: number) =>
      apiRequest<void>(ENDPOINTS.tags.detail(tagId), {
        method: 'DELETE',
        orgId,
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: tagKeys.all(orgId) });
      void queryClient.invalidateQueries({ queryKey: linkKeys.all(orgId) });
    },
  });
}

export function buildLinksFilterParams(params: {
  sort?: LinkSort;
  status?: LinkStatusFilter;
  q?: string;
  trashed?: boolean;
  tagIds?: number[];
  tagMode?: TagMatchMode;
  domainId?: number;
}): URLSearchParams {
  const q = new URLSearchParams();
  if (params.trashed) {
    q.set('trashed', '1');
  } else {
    if (params.sort) q.set('sort', params.sort);
    if (params.status) q.set('status', params.status);
  }
  if (params.domainId !== undefined) {
    q.set('domain_id', String(params.domainId));
  }
  if (params.tagIds && params.tagIds.length > 0) {
    q.set('tag_id', params.tagIds.join(','));
    if (params.tagIds.length > 1 && params.tagMode && params.tagMode !== 'all') {
      q.set('tag_mode', params.tagMode);
    }
  }
  if (params.q) q.set('q', params.q);
  return q;
}

export function fetchLinks(
  orgId: number,
  params: {
    limit?: number;
    sort?: LinkSort;
    status?: LinkStatusFilter;
    q?: string;
    cursor?: string;
    trashed?: boolean;
    tagIds?: number[];
    tagMode?: TagMatchMode;
    domainId?: number;
  },
  signal?: AbortSignal,
): Promise<ListLinksResponse> {
  const q = new URLSearchParams();
  if (params.limit) q.set('limit', String(params.limit));
  for (const [key, value] of buildLinksFilterParams(params).entries()) {
    q.append(key, value);
  }
  if (params.cursor) q.set('cursor', params.cursor);
  const suffix = q.toString() ? `?${q.toString()}` : '';
  return apiRequest<ListLinksResponse>(`${ENDPOINTS.links.listCreate}${suffix}`, { orgId, signal });
}

export function exportLinksCSV(
  orgId: number,
  params: {
    status?: LinkStatusFilter;
    q?: string;
    trashed?: boolean;
    tagIds?: number[];
    tagMode?: TagMatchMode;
    domainId?: number;
  },
  signal?: AbortSignal,
): Promise<string> {
  const q = buildLinksFilterParams({
    status: params.status,
    q: params.q,
    trashed: params.trashed,
    tagIds: params.tagIds,
    tagMode: params.tagMode,
    domainId: params.domainId,
  });
  const suffix = q.toString() ? `?${q.toString()}` : '';
  return apiDownloadFile(`${ENDPOINTS.links.export}${suffix}`, 'links.csv', { orgId, signal });
}

export function fetchLinkDetail(
  orgId: number,
  code: string,
  signal?: AbortSignal,
  domainId?: number,
): Promise<AdminLink> {
  return apiRequest<AdminLink>(ENDPOINTS.links.detail(code, domainId), { orgId, signal });
}

export function fetchLinkTitle(
  orgId: number,
  url: string,
  signal?: AbortSignal,
): Promise<{ title: string }> {
  return apiRequest<{ title: string }>(ENDPOINTS.links.fetchTitle, {
    method: 'POST',
    orgId,
    body: { url },
    signal,
  });
}

export function restoreLink(
  orgId: number,
  code: string,
  domainId?: number,
): Promise<AdminLink | undefined> {
  return apiRequest<AdminLink | undefined>(ENDPOINTS.links.restore(code, domainId), {
    method: 'POST',
    orgId,
  });
}

export function permanentDeleteLink(orgId: number, code: string, domainId?: number): Promise<void> {
  return apiRequest<void>(ENDPOINTS.links.permanentDelete(code, domainId), {
    method: 'DELETE',
    orgId,
  });
}

const RANGE_DAYS_MAP: Record<Exclude<StatsPresetRange, '24h'>, number> = {
  '7d': 7,
  '30d': 30,
  '90d': 90,
};

const UTC_DATE_RE = /^\d{4}-\d{2}-\d{2}$/;
const DAY_MS = 24 * 60 * 60 * 1000;

// formatUTCDateInput 返回 YYYY-MM-DD（UTC），与后端 link_clicks_daily.day 分区口径保持一致。
export function formatUTCDateInput(date: Date): string {
  return date.toISOString().slice(0, 10);
}

// parseUTCDateInput 严格解析 YYYY-MM-DD 为 UTC 零点时间，拒绝如 2026-02-31 的溢出日期。
export function parseUTCDateInput(raw: string): Date | null {
  if (!UTC_DATE_RE.test(raw)) return null;
  const parsed = new Date(`${raw}T00:00:00Z`);
  if (Number.isNaN(parsed.getTime()) || formatUTCDateInput(parsed) !== raw) {
    return null;
  }
  return parsed;
}

export function defaultCustomStatsWindow(now = new Date()): StatsCustomWindow {
  const toUtc = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate()));
  const fromUtc = new Date(toUtc.getTime() - 6 * DAY_MS);
  return {
    from: formatUTCDateInput(fromUtc),
    to: formatUTCDateInput(toUtc),
  };
}

export function validateCustomStatsWindow(window: StatsCustomWindow): string | null {
  if (!window.from || !window.to) {
    return '请选择完整的起始和结束日期';
  }
  const fromDate = parseUTCDateInput(window.from);
  const toDate = parseUTCDateInput(window.to);
  if (!fromDate || !toDate) {
    return '自定义日期格式无效';
  }
  if (fromDate.getTime() > toDate.getTime()) {
    return '起始日期不能晚于结束日期';
  }
  if (toDate.getTime() - fromDate.getTime() > MAX_STATS_RANGE_DAYS * DAY_MS) {
    return `单次查询跨度不能超过 ${MAX_STATS_RANGE_DAYS} 天`;
  }
  return null;
}

export function fetchLinkStats(
  orgId: number,
  code: string,
  range: StatsRange,
  custom?: StatsCustomWindow,
  signal?: AbortSignal,
  domainId?: number,
): Promise<LinkStats> {
  if (range === '24h') {
    const q = new URLSearchParams({ granularity: 'hour' });
    if (domainId !== undefined) q.set('domain_id', String(domainId));
    return apiRequest<LinkStats>(`${ENDPOINTS.links.stats(code)}?${q.toString()}`, {
      orgId,
      signal,
    });
  }
  if (range === 'custom') {
    const q = new URLSearchParams({
      granularity: 'day',
      from: `${custom?.from ?? ''}T00:00:00Z`,
      to: `${custom?.to ?? ''}T00:00:00Z`,
    });
    if (domainId !== undefined) q.set('domain_id', String(domainId));
    return apiRequest<LinkStats>(`${ENDPOINTS.links.stats(code)}?${q.toString()}`, {
      orgId,
      signal,
    });
  }
  const days = RANGE_DAYS_MAP[range];
  const to = new Date();
  const from = new Date(to.getTime() - Math.max(days - 1, 0) * DAY_MS);
  const q = new URLSearchParams({
    granularity: 'day',
    from: from.toISOString(),
    to: to.toISOString(),
  });
  if (domainId !== undefined) q.set('domain_id', String(domainId));
  return apiRequest<LinkStats>(`${ENDPOINTS.links.stats(code)}?${q.toString()}`, {
    orgId,
    signal,
  });
}

/*
  useInfiniteQuery 是 TanStack Query 对游标分页（cursor pagination）的原生抽象：
  每一页返回 next_cursor 作为下一页的 pageParam，切换 orgId、trashed、sort、status 或 q 时自动重置分页并取消旧请求。
*/
export function useInfiniteLinks(
  orgId: number,
  sort: LinkSort,
  status: LinkStatusFilter,
  q: string,
  trashed = false,
  tagIds: number[] = [],
  tagMode: TagMatchMode = 'all',
  domainId?: number,
) {
  return useInfiniteQuery({
    queryKey: linkKeys.list(
      orgId,
      trashed ? 'id' : sort,
      trashed ? '' : status,
      q,
      trashed,
      tagIds,
      tagMode,
      domainId,
    ),
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) =>
      fetchLinks(
        orgId,
        {
          limit: DEFAULT_LINKS_PAGE_SIZE,
          sort: trashed ? 'id' : sort,
          status: trashed ? undefined : status || undefined,
          q: q || undefined,
          cursor: pageParam,
          trashed,
          tagIds,
          tagMode,
          domainId,
        },
        signal,
      ),
    getNextPageParam: (lastPage) => lastPage.next_cursor,
  });
}

export function useLinkDetail(orgId: number, code: string, domainId?: number) {
  return useQuery({
    queryKey: linkKeys.detail(orgId, code, domainId),
    queryFn: ({ signal }) => fetchLinkDetail(orgId, code, signal, domainId),
    enabled: Boolean(code),
  });
}

// usePrefetchLinkDetail 在鼠标悬停或键盘聚焦统计入口时预热单链详情缓存。
export function usePrefetchLinkDetail(orgId: number) {
  const queryClient = useQueryClient();
  return useCallback(
    (code: string, domainId?: number) => {
      if (!code) return;
      void queryClient.prefetchQuery({
        queryKey: linkKeys.detail(orgId, code, domainId),
        queryFn: ({ signal }) => fetchLinkDetail(orgId, code, signal, domainId),
        staleTime: 30_000,
      });
    },
    [orgId, queryClient],
  );
}

export function useLinkStats(
  orgId: number,
  code: string,
  range: StatsRange,
  custom?: StatsCustomWindow,
  enabled = true,
  domainId?: number,
) {
  return useQuery({
    queryKey: linkKeys.stats(orgId, code, range, custom, domainId),
    queryFn: ({ signal }) => fetchLinkStats(orgId, code, range, custom, signal, domainId),
    enabled: Boolean(code) && enabled,
  });
}

function invalidateLinkRelatedCaches(
  queryClient: ReturnType<typeof useQueryClient>,
  orgId: number,
  includeMe = false,
): void {
  void queryClient.invalidateQueries({ queryKey: linkKeys.all(orgId) });
  void queryClient.invalidateQueries({ queryKey: tagKeys.all(orgId) });
  void queryClient.invalidateQueries({ queryKey: auditKeys.all(orgId) });
  void queryClient.invalidateQueries({ queryKey: domainKeys.all(orgId) });
  if (includeMe) {
    // 同步刷新 /me 让侧边栏与配额检测实时更新。
    void queryClient.invalidateQueries({ queryKey: authKeys.me });
  }
}

// 按 QueryClient 与 orgId 追踪已见过的进行中导入任务，避免测试间串态，并覆盖提交后极速完成或弹窗重开场景。
const trackedImportJobsByClient = new WeakMap<
  ReturnType<typeof useQueryClient>,
  Map<number, Set<number>>
>();

function getTrackedImportJobIds(
  queryClient: ReturnType<typeof useQueryClient>,
  orgId: number,
): Set<number> {
  let byOrg = trackedImportJobsByClient.get(queryClient);
  if (!byOrg) {
    byOrg = new Map<number, Set<number>>();
    trackedImportJobsByClient.set(queryClient, byOrg);
  }
  let ids = byOrg.get(orgId);
  if (!ids) {
    ids = new Set<number>();
    byOrg.set(orgId, ids);
  }
  return ids;
}

export function useCreateLink(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ idempotencyKey, ...body }: CreateLinkInput) =>
      apiRequest<AdminLink>(ENDPOINTS.links.listCreate, {
        method: 'POST',
        orgId,
        body,
        idempotencyKey,
      }),
    onSuccess: () => {
      invalidateLinkRelatedCaches(queryClient, orgId, true);
    },
  });
}

interface LinkMutationSnapshot {
  lists: Array<[QueryKey, InfiniteLinksData | undefined]>;
  details: Array<[QueryKey, AdminLink | undefined]>;
}

// 同步更新未带 domain_id（5 元组）与带显式 domain_id（6 元组）的单链详情缓存，避免编辑/拉新后视图读到旧版本。
export function syncLinkDetailCaches(
  queryClient: ReturnType<typeof useQueryClient>,
  orgId: number,
  link: AdminLink,
  domainId?: number,
): void {
  const resolvedDomainId = link.domain_id ?? domainId;
  queryClient.setQueryData(linkKeys.detail(orgId, link.code, resolvedDomainId), link);
  queryClient.setQueriesData<AdminLink>({ queryKey: linkKeys.detail(orgId, link.code) }, (old) =>
    old && sameLinkTarget(old, link.code, resolvedDomainId) ? link : old,
  );
}

async function snapshotLinkCaches(
  queryClient: ReturnType<typeof useQueryClient>,
  orgId: number,
  code: string,
  scope?: 'active' | 'trashed',
): Promise<LinkMutationSnapshot> {
  await queryClient.cancelQueries({ queryKey: linkKeys.listRoot(orgId, scope) });
  const detailPrefix = linkKeys.detail(orgId, code);
  await queryClient.cancelQueries({ queryKey: detailPrefix });
  return {
    lists: queryClient.getQueriesData<InfiniteLinksData>({
      queryKey: linkKeys.listRoot(orgId, scope),
    }),
    details: queryClient.getQueriesData<AdminLink>({
      queryKey: detailPrefix,
    }),
  };
}

function rollbackLinkCaches(
  queryClient: ReturnType<typeof useQueryClient>,
  snapshot: LinkMutationSnapshot | undefined,
) {
  if (!snapshot) return;
  for (const [key, data] of snapshot.lists) {
    queryClient.setQueryData(key, data);
  }
  for (const [key, data] of snapshot.details) {
    queryClient.setQueryData(key, data);
  }
}

function mapInfiniteListItems(
  queryClient: ReturnType<typeof useQueryClient>,
  listRootKey: QueryKey,
  transform: (items: AdminLink[]) => AdminLink[],
) {
  queryClient.setQueriesData<InfiniteLinksData>({ queryKey: listRootKey }, (old) => {
    if (!old) return old;
    return {
      ...old,
      pages: old.pages.map((page) => ({
        ...page,
        items: transform(page.items),
      })),
    };
  });
}

function applyOptimisticUpdate(item: AdminLink, payload: UpdateLinkInput): AdminLink {
  const nextExpires =
    payload.expires_at === null ? undefined : (payload.expires_at ?? item.expires_at);
  let nextStatus: LinkStatus = item.status;
  let nextDisabledAt = item.disabled_at;
  if (payload.disabled === true) {
    nextStatus = 'disabled';
    nextDisabledAt = item.disabled_at ?? new Date().toISOString();
  } else if (payload.disabled === false) {
    nextDisabledAt = undefined;
    nextStatus =
      nextExpires && new Date(nextExpires).getTime() <= Date.now() ? 'expired' : 'active';
  }
  return {
    ...item,
    url: payload.url ?? item.url,
    title: payload.title !== undefined ? payload.title : item.title,
    expires_at: nextExpires,
    disabled_at: nextDisabledAt,
    status: item.status === 'banned' ? 'banned' : nextStatus,
  };
}

export function useUpdateLink(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({
      code,
      domainId,
      payload,
    }: {
      code: string;
      domainId?: number;
      payload: UpdateLinkInput;
    }) =>
      apiRequest<AdminLink | undefined>(ENDPOINTS.links.detail(code, domainId), {
        method: 'PATCH',
        orgId,
        body: payload,
      }),
    onMutate: async ({ code, domainId, payload }) => {
      const snapshot = await snapshotLinkCaches(queryClient, orgId, code, 'active');
      mapInfiniteListItems(queryClient, linkKeys.listRoot(orgId, 'active'), (items) =>
        items.map((item) =>
          sameLinkTarget(item, code, domainId) ? applyOptimisticUpdate(item, payload) : item,
        ),
      );
      queryClient.setQueriesData<AdminLink>({ queryKey: linkKeys.detail(orgId, code) }, (old) =>
        old && sameLinkTarget(old, code, domainId) ? applyOptimisticUpdate(old, payload) : old,
      );
      return snapshot;
    },
    onError: (_err, _vars, snapshot) => {
      rollbackLinkCaches(queryClient, snapshot);
    },
    onSuccess: (updated, { code, domainId }) => {
      if (updated) {
        const resolvedDomainId = updated.domain_id ?? domainId;
        syncLinkDetailCaches(queryClient, orgId, updated, resolvedDomainId);
        mapInfiniteListItems(queryClient, linkKeys.listRoot(orgId, 'active'), (items) =>
          items.map((item) => (sameLinkTarget(item, code, resolvedDomainId) ? updated : item)),
        );
      }
    },
    onSettled: () => {
      invalidateLinkRelatedCaches(queryClient, orgId);
    },
  });
}

export function useBulkLinkAction(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (payload: BulkLinkActionRequest) =>
      apiRequest<BulkLinkActionResponse>(ENDPOINTS.links.bulk, {
        method: 'POST',
        orgId,
        body: payload,
      }),
    onSuccess: () => {
      invalidateLinkRelatedCaches(queryClient, orgId, true);
    },
  });
}

export function useBulkImportHistory(orgId: number, enabled = true) {
  const queryClient = useQueryClient();
  const sseStatus = useEventStreamStatus(orgId);
  return useQuery({
    queryKey: linkImportKeys.list(orgId),
    enabled,
    queryFn: async ({ signal }) => {
      const res = await apiRequest<ListImportJobsResponse>(
        `${ENDPOINTS.linkImports.listCreate}?limit=20`,
        {
          orgId,
          signal,
        },
      );
      const tracked = getTrackedImportJobIds(queryClient, orgId);
      let transitioned = false;
      for (const job of res.items) {
        if (job.status === 'pending' || job.status === 'running') {
          tracked.add(job.id);
        } else if ((job.status === 'completed' || job.status === 'failed') && tracked.has(job.id)) {
          tracked.delete(job.id);
          transitioned = true;
        }
      }
      // SSE 关闭或断线时由轮询感知导入终态，主动刷新短链/标签/域名/审计及 /me 配额缓存。
      if (transitioned) {
        invalidateLinkRelatedCaches(queryClient, orgId, true);
      }
      return res;
    },
    refetchInterval: (query) => {
      const items = query.state.data?.items;
      if (!items?.some((j) => j.status === 'pending' || j.status === 'running')) {
        return false;
      }
      // SSE 长连接健康时由服务端推送 progress/completed，轮询退守为 30 秒兜底对账；断线或暂停时保留 2.5 秒轮询。
      return sseStatus === 'open' ? 30_000 : 2_500;
    },
  });
}

export function useCreateBulkImport(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({
      filename,
      csvText,
      idempotencyKey,
    }: {
      filename: string;
      csvText: string;
      idempotencyKey: string;
    }) => {
      const q = new URLSearchParams();
      if (filename) q.set('filename', filename);
      const suffix = q.toString() ? `?${q.toString()}` : '';
      return apiRequest<ImportJob>(`${ENDPOINTS.linkImports.listCreate}${suffix}`, {
        method: 'POST',
        orgId,
        rawBody: csvText,
        contentType: 'text/csv; charset=utf-8',
        idempotencyKey,
      });
    },
    onSuccess: (created) => {
      if (created.status === 'pending' || created.status === 'running') {
        getTrackedImportJobIds(queryClient, orgId).add(created.id);
      } else {
        invalidateLinkRelatedCaches(queryClient, orgId, true);
      }
      void queryClient.invalidateQueries({ queryKey: linkImportKeys.all(orgId) });
      void queryClient.invalidateQueries({ queryKey: auditKeys.all(orgId) });
    },
  });
}

export function useBulkImportErrors(orgId: number, jobId: number | null) {
  return useQuery({
    queryKey: linkImportKeys.errors(orgId, jobId ?? 0),
    enabled: jobId !== null && jobId > 0,
    queryFn: ({ signal }) =>
      apiRequest<ListImportJobErrorsResponse>(`${ENDPOINTS.linkImports.errors(jobId!)}?limit=50`, {
        orgId,
        signal,
      }),
  });
}

export function downloadBulkImportErrorsCSV(
  orgId: number,
  jobId: number,
  signal?: AbortSignal,
): Promise<string> {
  return apiDownloadFile(ENDPOINTS.linkImports.errorsCSV(jobId), `import-${jobId}-errors.csv`, {
    orgId,
    signal,
  });
}

export function useDeleteLink(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (input: LinkRefInput) => {
      const { code, domainId } = normalizeLinkRef(input);
      return apiRequest<void>(ENDPOINTS.links.detail(code, domainId), {
        method: 'DELETE',
        orgId,
      });
    },
    onMutate: async (input) => {
      const { code, domainId } = normalizeLinkRef(input);
      const snapshot = await snapshotLinkCaches(queryClient, orgId, code, 'active');
      mapInfiniteListItems(queryClient, linkKeys.listRoot(orgId, 'active'), (items) =>
        items.filter((item) => !sameLinkTarget(item, code, domainId)),
      );
      return snapshot;
    },
    onError: (_err, _input, snapshot) => {
      rollbackLinkCaches(queryClient, snapshot);
    },
    onSettled: () => {
      invalidateLinkRelatedCaches(queryClient, orgId);
    },
  });
}

export function useRestoreLink(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (input: LinkRefInput) => {
      const { code, domainId } = normalizeLinkRef(input);
      return restoreLink(orgId, code, domainId);
    },
    onMutate: async (input) => {
      const { code, domainId } = normalizeLinkRef(input);
      const snapshot = await snapshotLinkCaches(queryClient, orgId, code, 'trashed');
      mapInfiniteListItems(queryClient, linkKeys.listRoot(orgId, 'trashed'), (items) =>
        items.filter((item) => !sameLinkTarget(item, code, domainId)),
      );
      return snapshot;
    },
    onError: (_err, _input, snapshot) => {
      rollbackLinkCaches(queryClient, snapshot);
    },
    onSettled: () => {
      invalidateLinkRelatedCaches(queryClient, orgId);
    },
  });
}

export function usePermanentDeleteLink(orgId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (input: LinkRefInput) => {
      const { code, domainId } = normalizeLinkRef(input);
      return permanentDeleteLink(orgId, code, domainId);
    },
    onMutate: async (input) => {
      const { code, domainId } = normalizeLinkRef(input);
      const snapshot = await snapshotLinkCaches(queryClient, orgId, code, 'trashed');
      mapInfiniteListItems(queryClient, linkKeys.listRoot(orgId, 'trashed'), (items) =>
        items.filter((item) => !sameLinkTarget(item, code, domainId)),
      );
      return snapshot;
    },
    onError: (_err, _input, snapshot) => {
      rollbackLinkCaches(queryClient, snapshot);
    },
    onSettled: () => {
      invalidateLinkRelatedCaches(queryClient, orgId);
    },
  });
}
