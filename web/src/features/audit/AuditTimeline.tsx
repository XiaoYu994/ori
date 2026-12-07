import { useMemo } from 'react';
import { ArrowRight, Bot, KeyRound, Terminal, User } from 'lucide-react';
import { Link, useLocation } from 'react-router';
import { routes } from '@/app/routes';
import { CopyButton } from '@/components/CopyButton';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { cn } from '@/lib/cn';
import { formatDateTime } from '@/lib/format';
import type { AuditActorKind, AuditEvent } from './api';
import {
  ACTION_META,
  actorLabel,
  dateGroupLabel,
  formatClockTime,
  metadataEntries,
  TARGET_TYPE_LABELS,
} from './audit-display';

function ActorIcon({ kind }: { kind: AuditActorKind }) {
  switch (kind) {
    case 'user':
      return <User className="size-4" />;
    case 'api_key':
      return <KeyRound className="size-4" />;
    case 'operator':
      return <Terminal className="size-4" />;
    case 'system':
    default:
      return <Bot className="size-4" />;
  }
}

function readAuditDomainId(metadata: Record<string, unknown>): number | undefined {
  const raw = metadata.domain_id;
  if (typeof raw === 'number' && Number.isSafeInteger(raw) && raw >= 0) {
    return raw;
  }
  return undefined;
}

export interface AuditTimelineProps {
  orgId: number;
  events: AuditEvent[];
  hideTarget?: boolean;
  hasNextPage?: boolean;
  isFetchingNextPage?: boolean;
  onLoadMore?: () => void;
}

export function AuditTimeline({
  orgId,
  events,
  hideTarget = false,
  hasNextPage = false,
  isFetchingNextPage = false,
  onLoadMore,
}: AuditTimelineProps) {
  const location = useLocation();
  const fromState = { from: location.pathname + location.search };
  const groupedEvents = useMemo(() => {
    const groups: Array<{ dateLabel: string; items: AuditEvent[] }> = [];
    for (const ev of events) {
      const label = dateGroupLabel(ev.created_at);
      const last = groups[groups.length - 1];
      if (!last || last.dateLabel !== label) {
        groups.push({ dateLabel: label, items: [ev] });
      } else {
        last.items.push(ev);
      }
    }
    return groups;
  }, [events]);

  return (
    <div className="space-y-5">
      {groupedEvents.map((group) => (
        <section key={group.dateLabel} className="space-y-2">
          <div className="flex items-center gap-2 px-1">
            <span className="hl-swipe-yellow px-2 py-0.5 text-xs font-bold text-ink">
              {group.dateLabel}
            </span>
            <span className="h-px flex-1 border-t border-dashed border-ink/25" />
          </div>

          <div className="divide-y divide-border-soft overflow-hidden rounded-2xl border-[1.25px] border-ink bg-card">
            {group.items.map((ev) => {
              const actionMeta = ACTION_META[ev.action] ?? {
                label: ev.action,
                variant: 'outline' as const,
              };
              const targetLabel = TARGET_TYPE_LABELS[ev.target_type] ?? ev.target_type;
              const details = metadataEntries(ev.metadata);
              const linkTargetReachable =
                ev.target_type === 'link' &&
                ev.action !== 'link.delete' &&
                ev.action !== 'link.purge';
              const linkDomainId = linkTargetReachable ? readAuditDomainId(ev.metadata) : undefined;

              return (
                <div
                  key={ev.id}
                  className="group flex flex-col gap-2.5 px-4 py-3.5 transition-colors hover:bg-paper-warm/45"
                >
                  <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
                    <div className="flex min-w-0 items-center gap-3">
                      <span className="flex size-8 shrink-0 items-center justify-center rounded-lg border-[1.25px] border-ink/80 bg-paper-warm text-ink">
                        <ActorIcon kind={ev.actor_kind} />
                      </span>
                      <div className="flex min-w-0 flex-wrap items-center gap-2">
                        <Badge variant={actionMeta.variant} className="px-2 py-0.5 text-xs">
                          {actionMeta.label}
                        </Badge>
                        <span
                          className="truncate text-sm font-semibold text-ink"
                          title={actorLabel(ev)}
                        >
                          {actorLabel(ev)}
                        </span>
                        {ev.actor_kind === 'user' && ev.actor_email && ev.actor_name && (
                          <span
                            className="hidden truncate text-xs text-muted-foreground sm:inline"
                            title={ev.actor_email}
                          >
                            {ev.actor_email}
                          </span>
                        )}
                        {!hideTarget && (
                          <>
                            <ArrowRight
                              className="size-3.5 shrink-0 text-ink/40"
                              aria-hidden="true"
                            />
                            <span className="inline-flex items-center gap-1 rounded-md border border-ink/35 bg-paper-warm px-1.5 py-0.5 text-xs text-ink">
                              <span className="text-muted-foreground">{targetLabel}</span>
                              {linkTargetReachable ? (
                                <Link
                                  to={routes.linkStats(orgId, ev.target_id, {
                                    domainId: linkDomainId,
                                  })}
                                  state={fromState}
                                  className="font-mono font-bold text-ink underline decoration-hl-yellow decoration-2 underline-offset-2 hover:bg-hl-yellow/40"
                                >
                                  {ev.target_id}
                                </Link>
                              ) : (
                                <code className="font-mono font-semibold text-ink">
                                  {ev.target_id}
                                </code>
                              )}
                            </span>
                          </>
                        )}
                      </div>
                    </div>

                    <div className="flex shrink-0 items-center gap-1.5 pl-11 sm:pl-0">
                      {ev.request_id && (
                        <span className="inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 font-mono text-xs text-muted-foreground opacity-80 transition-opacity group-hover:opacity-100">
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <span className="inline-flex items-center">
                                <span className="hidden max-w-[110px] truncate md:inline">
                                  {ev.request_id}
                                </span>
                                <span className="font-sans md:hidden">请求编号</span>
                              </span>
                            </TooltipTrigger>
                            <TooltipContent>请求编号：{ev.request_id}</TooltipContent>
                          </Tooltip>
                          <CopyButton
                            value={ev.request_id}
                            label={`复制请求编号 ${ev.request_id}`}
                            toastMessage="已复制请求编号"
                          />
                        </span>
                      )}
                      <Tooltip>
                        <TooltipTrigger asChild>
                          <span className="font-mono text-xs whitespace-nowrap text-muted-foreground tabular-nums">
                            {formatClockTime(ev.created_at)}
                          </span>
                        </TooltipTrigger>
                        <TooltipContent>{formatDateTime(ev.created_at)}</TooltipContent>
                      </Tooltip>
                    </div>
                  </div>

                  {details.length > 0 && (
                    <div className="flex flex-wrap gap-1.5 pl-11">
                      {details.map((entry) => (
                        <span
                          key={entry.key}
                          title={`${entry.label}: ${entry.value}`}
                          className={cn(
                            'inline-flex max-w-full items-center gap-1 rounded-md px-2 py-0.5 text-xs',
                            entry.isDiff
                              ? 'border border-ink/40 bg-hl-yellow/45 font-medium text-ink'
                              : 'bg-paper-warm text-ink-secondary',
                          )}
                        >
                          <span className="text-muted-foreground">{entry.label}:</span>
                          <span className="truncate font-mono text-ink">{entry.value}</span>
                        </span>
                      ))}
                    </div>
                  )}
                </div>
              );
            })}
          </div>
        </section>
      ))}

      {hasNextPage && onLoadMore && (
        <div className="flex justify-center pt-1">
          <Button variant="outline" size="sm" disabled={isFetchingNextPage} onClick={onLoadMore}>
            {isFetchingNextPage ? '加载中…' : '加载更多记录'}
          </Button>
        </div>
      )}
    </div>
  );
}
