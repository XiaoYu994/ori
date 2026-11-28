import { useQuery } from '@tanstack/react-query';
import { apiRequest } from '@/lib/api-client';
import { ENDPOINTS } from '@/lib/endpoints';
import type { components } from '@/lib/openapi.generated';

export type OrgOverview = components['schemas']['OrgOverviewResponse'];
export type OrgOverviewSummary = components['schemas']['OrgOverviewSummary'];
export type OrgOverviewDay = components['schemas']['OrgOverviewDay'];
export type OrgOverviewDimensionItem = components['schemas']['OrgOverviewDimensionItem'];
export type OrgOverviewDimensions = components['schemas']['OrgOverviewDimensions'];
export type OrgOverviewTopLink = components['schemas']['OrgOverviewTopLink'];
export type OrgOverviewTagItem = components['schemas']['OrgOverviewTagItem'];
export type OrgOverviewUntaggedSummary = components['schemas']['OrgOverviewUntaggedSummary'];
export type TagColor = components['schemas']['TagColor'];
export type LinkStatus = components['schemas']['LinkStatus'];

export type OverviewRange = '7d' | '30d' | '90d';
export type OverviewDays = 7 | 30 | 90;

export function parseOverviewRange(raw: string | null): OverviewRange {
  if (raw === '30d' || raw === '90d') return raw;
  return '7d';
}

export function rangeToDays(range: OverviewRange): OverviewDays {
  switch (range) {
    case '7d':
      return 7;
    case '30d':
      return 30;
    case '90d':
      return 90;
  }
}

export const overviewKeys = {
  all: (orgId: number) => ['orgs', orgId, 'overview'] as const,
  detail: (orgId: number, days: OverviewDays) => ['orgs', orgId, 'overview', days] as const,
};

export function fetchOrgOverview(
  orgId: number,
  days: OverviewDays,
  signal?: AbortSignal,
): Promise<OrgOverview> {
  return apiRequest<OrgOverview>(`${ENDPOINTS.analytics.overview}?days=${days}`, {
    orgId,
    signal,
  });
}

export function useOrgOverview(orgId: number, days: OverviewDays, enabled = true) {
  return useQuery({
    queryKey: overviewKeys.detail(orgId, days),
    queryFn: ({ signal }) => fetchOrgOverview(orgId, days, signal),
    enabled,
  });
}
