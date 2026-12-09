import { useEffect, useRef } from 'react';
import { type InfiniteData, useQueryClient } from '@tanstack/react-query';
import { toast } from 'sonner';
import { auditKeys } from '@/features/audit/api';
import { authKeys } from '@/features/auth/api';
import { domainKeys } from '@/features/domains/api';
import {
  type AdminLink,
  type ListLinksResponse,
  linkImportKeys,
  linkKeys,
  tagKeys,
} from '@/features/links/api';
import { overviewKeys } from '@/features/overview/api';
import { webhookKeys } from '@/features/webhooks/api';
import { ENDPOINTS } from '@/lib/endpoints';
import { type ServerSentEvent, useEventSource } from '@/lib/event-source';
import type { components } from '@/lib/openapi.generated';

export type OrgSSEEvent = components['schemas']['SSEEvent'];
export type OrgSSEEventType = components['schemas']['SSEEventType'];

const KNOWN_SSE_EVENT_TYPES = new Set<string>([
  'domain.verified',
  'domain.verify_failed',
  'link.bulk_import.progress',
  'link.bulk_import.completed',
  'link.bulk_import.failed',
  'link.risk_scan.banned',
  'link.risk_scan.passed',
  'webhook.delivery.succeeded',
  'webhook.delivery.failed',
  'webhook.auto_disabled',
]);

function parseOrgSSEEvent(frame: ServerSentEvent): OrgSSEEvent | null {
  if (!frame.data) return null;
  try {
    const parsed: unknown = JSON.parse(frame.data);
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
      return null;
    }
    const obj = parsed as Record<string, unknown>;
    if (
      typeof obj.id !== 'string' ||
      typeof obj.type !== 'string' ||
      !KNOWN_SSE_EVENT_TYPES.has(obj.type) ||
      typeof obj.resource_type !== 'string' ||
      typeof obj.resource_id !== 'string' ||
      typeof obj.summary !== 'string' ||
      typeof obj.occurred_at !== 'string'
    ) {
      return null;
    }
    return parsed as OrgSSEEvent;
  } catch {
    return null;
  }
}

function readStringField(
  data: Record<string, unknown> | undefined,
  key: string,
): string | undefined {
  const val = data?.[key];
  return typeof val === 'string' && val ? val : undefined;
}

function readNumberField(
  data: Record<string, unknown> | undefined,
  key: string,
): number | undefined {
  const val = data?.[key];
  return typeof val === 'number' && Number.isSafeInteger(val) && val >= 0 ? val : undefined;
}

function patchBannedLinkCaches(
  queryClient: ReturnType<typeof useQueryClient>,
  orgId: number,
  ev: OrgSSEEvent,
): void {
  const code = readStringField(ev.data, 'code') ?? ev.resource_id;
  if (!code) return;
  const domainId = readNumberField(ev.data, 'domain_id');
  const banReason = readStringField(ev.data, 'ban_reason') as AdminLink['ban_reason'] | undefined;

  const matchesTarget = (item: AdminLink): boolean => {
    if (item.code !== code) return false;
    return domainId === undefined || (item.domain_id ?? 0) === domainId;
  };

  const patchLink = (item: AdminLink): AdminLink => ({
    ...item,
    status: 'banned',
    banned_at: item.banned_at ?? ev.occurred_at,
    ban_reason: banReason ?? item.ban_reason,
  });

  queryClient.setQueriesData<InfiniteData<ListLinksResponse, string | undefined>>(
    { queryKey: linkKeys.listRoot(orgId, 'active') },
    (old) => {
      if (!old) return old;
      return {
        ...old,
        pages: old.pages.map((page) => ({
          ...page,
          items: page.items.map((item) => (matchesTarget(item) ? patchLink(item) : item)),
        })),
      };
    },
  );
  // 同时命中未带 domain_id（5 元组）与带显式 domain_id（6 元组）详情缓存，按域精确补丁避免误伤他域同短码。
  queryClient.setQueriesData<AdminLink>({ queryKey: linkKeys.detail(orgId, code) }, (old) =>
    old && matchesTarget(old) ? patchLink(old) : old,
  );
}

const WORKSPACE_INVALIDATE_DEBOUNCE_MS = 150;
const MAX_SEEN_EVENT_IDS = 200;

/*
  useOrgEvents 在已进入组织工作区且服务端能力开启（features.events=true）时保持组织级 SSE 长连接：
  收到风控或 Webhook 异步终态事件后，精准更新/失效 TanStack Query 缓存并弹出克制的非打断式提示；
  对同 id 重放事件做有界去重，并对重连/resync 与导入进度失效做短窗口合并防抖（Notify-then-Fetch）。
*/
export function useOrgEvents(orgId: number, enabled: boolean): void {
  const queryClient = useQueryClient();
  const seenIdsRef = useRef<{ list: string[]; set: Set<string> }>({
    list: [],
    set: new Set<string>(),
  });
  const workspaceTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const progressTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    seenIdsRef.current = { list: [], set: new Set<string>() };
    return () => {
      if (workspaceTimerRef.current !== null) {
        globalThis.clearTimeout(workspaceTimerRef.current);
        workspaceTimerRef.current = null;
      }
      if (progressTimerRef.current !== null) {
        globalThis.clearTimeout(progressTimerRef.current);
        progressTimerRef.current = null;
      }
    };
  }, [orgId]);

  function invalidateWorkspaceCaches(): void {
    void queryClient.invalidateQueries({ queryKey: linkKeys.all(orgId) });
    void queryClient.invalidateQueries({ queryKey: linkImportKeys.all(orgId) });
    void queryClient.invalidateQueries({ queryKey: domainKeys.all(orgId) });
    void queryClient.invalidateQueries({ queryKey: webhookKeys.list(orgId) });
    void queryClient.invalidateQueries({ queryKey: auditKeys.all(orgId) });
    void queryClient.invalidateQueries({ queryKey: overviewKeys.all(orgId) });
  }

  function scheduleWorkspaceInvalidate(): void {
    if (workspaceTimerRef.current !== null) {
      globalThis.clearTimeout(workspaceTimerRef.current);
    }
    workspaceTimerRef.current = globalThis.setTimeout(() => {
      workspaceTimerRef.current = null;
      invalidateWorkspaceCaches();
    }, WORKSPACE_INVALIDATE_DEBOUNCE_MS);
  }

  function scheduleProgressInvalidate(): void {
    if (progressTimerRef.current !== null) {
      return;
    }
    progressTimerRef.current = globalThis.setTimeout(() => {
      progressTimerRef.current = null;
      void queryClient.invalidateQueries({ queryKey: linkImportKeys.all(orgId) });
    }, WORKSPACE_INVALIDATE_DEBOUNCE_MS);
  }

  function handleEvent(frame: ServerSentEvent): void {
    const ev = parseOrgSSEEvent(frame);
    if (!ev) return;

    if (ev.id !== '') {
      const seen = seenIdsRef.current;
      if (seen.set.has(ev.id)) return;
      seen.set.add(ev.id);
      seen.list.push(ev.id);
      if (seen.list.length > MAX_SEEN_EVENT_IDS) {
        const oldest = seen.list.shift();
        if (oldest !== undefined) seen.set.delete(oldest);
      }
    }

    switch (ev.type) {
      case 'link.bulk_import.progress':
        scheduleProgressInvalidate();
        break;

      case 'link.bulk_import.completed': {
        void queryClient.invalidateQueries({ queryKey: linkImportKeys.all(orgId) });
        void queryClient.invalidateQueries({ queryKey: linkKeys.all(orgId) });
        void queryClient.invalidateQueries({ queryKey: tagKeys.all(orgId) });
        void queryClient.invalidateQueries({ queryKey: auditKeys.all(orgId) });
        void queryClient.invalidateQueries({ queryKey: overviewKeys.all(orgId) });
        void queryClient.invalidateQueries({ queryKey: authKeys.me });
        const failedRows = typeof ev.data?.failed_rows === 'number' ? ev.data.failed_rows : 0;
        if (failedRows > 0) {
          toast.warning(ev.summary);
        } else {
          toast.success(ev.summary);
        }
        break;
      }

      case 'link.bulk_import.failed':
        void queryClient.invalidateQueries({ queryKey: linkImportKeys.all(orgId) });
        void queryClient.invalidateQueries({ queryKey: auditKeys.all(orgId) });
        toast.error(ev.summary);
        break;

      case 'link.risk_scan.banned':
        patchBannedLinkCaches(queryClient, orgId, ev);
        void queryClient.invalidateQueries({ queryKey: linkKeys.all(orgId) });
        void queryClient.invalidateQueries({ queryKey: auditKeys.all(orgId) });
        void queryClient.invalidateQueries({ queryKey: overviewKeys.all(orgId) });
        toast.warning(ev.summary);
        break;

      case 'link.risk_scan.passed':
        void queryClient.invalidateQueries({ queryKey: linkKeys.all(orgId) });
        break;

      case 'webhook.delivery.succeeded':
        void queryClient.invalidateQueries({ queryKey: webhookKeys.list(orgId) });
        if (readStringField(ev.data, 'event') === 'webhook.ping') {
          toast.success(ev.summary);
        }
        break;

      case 'webhook.delivery.failed':
        void queryClient.invalidateQueries({ queryKey: webhookKeys.list(orgId) });
        toast.error(ev.summary);
        break;

      case 'webhook.auto_disabled':
        void queryClient.invalidateQueries({ queryKey: webhookKeys.list(orgId) });
        void queryClient.invalidateQueries({ queryKey: auditKeys.all(orgId) });
        toast.warning(ev.summary);
        break;

      case 'domain.verified':
        void queryClient.invalidateQueries({ queryKey: domainKeys.list(orgId) });
        void queryClient.invalidateQueries({ queryKey: auditKeys.all(orgId) });
        toast.success(ev.summary);
        break;

      case 'domain.verify_failed':
        void queryClient.invalidateQueries({ queryKey: domainKeys.list(orgId) });
        void queryClient.invalidateQueries({ queryKey: auditKeys.all(orgId) });
        toast.error(ev.summary);
        break;
    }
  }

  useEventSource({
    url: ENDPOINTS.events,
    orgId,
    enabled: enabled && orgId > 0,
    onEvent: handleEvent,
    onResync: scheduleWorkspaceInvalidate,
    onReconnect: scheduleWorkspaceInvalidate,
  });
}
