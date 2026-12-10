import { useEffect, useState } from 'react';
import { CheckCircle2, Globe, Loader2, Plus, RefreshCw, ShieldAlert, Trash2 } from 'lucide-react';
import { toast } from 'sonner';
import { useCurrentOrg } from '@/app/org-context';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { CopyButton } from '@/components/CopyButton';
import { CourierCat } from '@/components/CourierCat';
import { EmptyState } from '@/components/EmptyState';
import { ErrorAlert } from '@/components/ErrorAlert';
import { PageHeader } from '@/components/PageHeader';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Skeleton } from '@/components/ui/skeleton';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { useCapabilities } from '@/features/auth/api';
import { canManageDomains } from '@/features/auth/permissions';
import { APIError, getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { MAX_DOMAINS_PER_TENANT } from '@/lib/constants';
import { translateDomainVerifyError } from '@/lib/error-messages';
import { formatDateTime, formatNumber, formatRelativeTime } from '@/lib/format';
import { useDocumentTitle } from '@/lib/use-document-title';
import {
  type CustomDomain,
  type DomainStatus,
  useDeleteDomain,
  useDomains,
  useVerifyDomain,
} from './api';
import { DomainFormDialog } from './DomainFormDialog';

const STATUS_META: Record<
  DomainStatus,
  { label: string; variant: 'success' | 'secondary' | 'destructive' }
> = {
  verified: { label: '已验证', variant: 'success' },
  pending: { label: '待验证', variant: 'secondary' },
  failed: { label: '验证失败', variant: 'destructive' },
};

interface DomainDNSGuide {
  isApex: boolean;
  relativeTXTHost: string;
  fullTXTHost: string;
  relativeTrafficHost: string;
}

/*
  按常规二级主域推导 DNSPod / 阿里云 DNS 面板所需的相对主机记录，避免用户直接粘贴 FQDN 导致主域名被重复拼接：
  - 两段根域名（如 oril.ink）：TXT 主机记录为 `_ori-verify`，流量接入主机记录为 `@`；
  - 三段及以上子域名（如 go.oril.ink）：TXT 主机记录为 `_ori-verify.go`，流量接入主机记录为 `go`。
*/
function parseDomainDNSGuide(host: string, txtRecordHost: string): DomainDNSGuide {
  const labels = host.split('.').filter(Boolean);
  const isApex = labels.length <= 2;
  const subPrefix = isApex ? '' : labels.slice(0, -2).join('.');
  return {
    isApex,
    relativeTXTHost: subPrefix ? `_ori-verify.${subPrefix}` : '_ori-verify',
    fullTXTHost: txtRecordHost,
    relativeTrafficHost: subPrefix || '@',
  };
}

export function DomainsPage() {
  const { org } = useCurrentOrg();
  const canManage = canManageDomains(org.role);
  const capabilitiesQuery = useCapabilities();
  const domainsEnabled =
    capabilitiesQuery.isSuccess && Boolean(capabilitiesQuery.data.features.domains);
  const domainsDisabledByServer =
    capabilitiesQuery.isSuccess && !capabilitiesQuery.data.features.domains;
  const eventsEnabled =
    capabilitiesQuery.isSuccess && Boolean(capabilitiesQuery.data.features.events);

  useDocumentTitle(`自定义域名 · ${org.name}`);

  const [formOpenOrgId, setFormOpenOrgId] = useState<number | null>(null);
  const [verifyingId, setVerifyingId] = useState<number | null>(null);
  const [queuedVerify, setQueuedVerify] = useState<
    Record<number, { baseline: string; remainingPolls: number }>
  >({});
  const [deleteState, setDeleteState] = useState<{
    orgId: number;
    domain: CustomDomain;
    force: boolean;
  } | null>(null);

  const formOpen = formOpenOrgId === org.id;
  const activeDelete = deleteState && deleteState.orgId === org.id ? deleteState : null;

  const domainsQuery = useDomains(org.id, domainsEnabled);
  const verifyDomain = useVerifyDomain(org.id);
  const deleteDomain = useDeleteDomain(org.id);

  function domainVersionKey(dom: CustomDomain): string {
    return `${dom.status}|${dom.last_checked_at ?? ''}|${dom.updated_at}`;
  }

  const domains = domainsQuery.data ?? [];
  const awaitingVerifyIds = new Set<number>();
  let needsFallbackPoll = false;
  for (const dom of domains) {
    const entry = queuedVerify[dom.id];
    if (!entry) continue;
    if (domainVersionKey(dom) !== entry.baseline) continue;
    if (entry.remainingPolls <= 0) continue;
    awaitingVerifyIds.add(dom.id);
    if (!eventsEnabled) {
      needsFallbackPoll = true;
    }
  }

  const { refetch: refetchDomains } = domainsQuery;
  const hasAnyAwaiting = awaitingVerifyIds.size > 0;

  // 未开启 SSE 时为刚触发 DNS 校验的域名提供有限次短轮询兜底；开启 SSE 时仍设定时自动释放按钮态防永久等待。
  useEffect(() => {
    if (!hasAnyAwaiting) return;
    const timer = window.setInterval(() => {
      if (needsFallbackPoll) {
        void refetchDomains();
      }
      setQueuedVerify((prev) => {
        const next: Record<number, { baseline: string; remainingPolls: number }> = {};
        for (const [idStr, item] of Object.entries(prev)) {
          if (item.remainingPolls > 1) {
            next[Number(idStr)] = { ...item, remainingPolls: item.remainingPolls - 1 };
          }
        }
        return next;
      });
    }, 2000);
    return () => window.clearInterval(timer);
  }, [hasAnyAwaiting, needsFallbackPoll, refetchDomains]);

  async function handleVerify(domain: CustomDomain) {
    setVerifyingId(domain.id);
    try {
      const updated = await verifyDomain.mutateAsync(domain.id);
      if (domain.status !== 'verified' && updated.status === 'verified') {
        toast.success(`域名 ${updated.host} 已验证通过`);
      } else {
        setQueuedVerify((prev) => ({
          ...prev,
          [domain.id]: { baseline: domainVersionKey(updated), remainingPolls: 5 },
        }));
        toast.success(
          eventsEnabled
            ? '已提交 DNS TXT 校验任务，结果将通过实时通知更新'
            : '已提交 DNS TXT 校验任务，正在自动刷新校验状态',
        );
      }
    } catch (err) {
      toast.error(getErrorMessage(err));
    } finally {
      setVerifyingId(null);
    }
  }

  async function handleConfirmDelete() {
    if (!activeDelete) return;
    const { domain, force } = activeDelete;
    try {
      await deleteDomain.mutateAsync({ id: domain.id, force });
      toast.success(`已删除自定义域名 ${domain.host}`);
      setDeleteState(null);
    } catch (err) {
      if (err instanceof APIError && err.code === 'DOMAIN_IN_USE' && !force) {
        setDeleteState({ orgId: org.id, domain, force: true });
        toast.warning(`域名 ${domain.host} 下仍有活跃短链，请确认是否强制删除`);
        return;
      }
      toast.error(getErrorMessage(err));
    }
  }

  if (capabilitiesQuery.isError) {
    return (
      <div className="space-y-6">
        <PageHeader title="自定义域名" />
        <ErrorAlert
          message={`功能状态加载失败：${getErrorMessage(capabilitiesQuery.error)}`}
          error={capabilitiesQuery.error}
          onRetry={() => void capabilitiesQuery.refetch()}
        />
      </div>
    );
  }

  if (domainsDisabledByServer) {
    return (
      <div className="space-y-6">
        <PageHeader title="自定义域名" />
        <EmptyState
          icon={Globe}
          illustration={<CourierCat pose="shield" />}
          title="自定义域名功能暂未开启"
          description="当前部署实例尚未启用自定义品牌域名模块，请联系管理员开启。"
        />
      </div>
    );
  }

  const count = domains.length;
  const reachedLimit = count >= MAX_DOMAINS_PER_TENANT;
  const hasPendingDomains = domains.some((dom) => dom.status !== 'verified');

  const addButton = !canManage ? null : reachedLimit ? (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className="inline-flex">
          <Button size="sm" variant="highlight" disabled>
            <Plus className="size-4" />
            添加域名
          </Button>
        </span>
      </TooltipTrigger>
      <TooltipContent>
        已达当前组织上限（{count} / {MAX_DOMAINS_PER_TENANT}），如需新增请先移除闲置域名
      </TooltipContent>
    </Tooltip>
  ) : (
    <Button
      size="sm"
      variant="highlight"
      disabled={!domainsEnabled}
      onClick={() => setFormOpenOrgId(org.id)}
    >
      <Plus className="size-4" />
      添加域名
    </Button>
  );

  return (
    <div className="space-y-6">
      <PageHeader
        title="自定义域名"
        actions={
          <>
            {domainsQuery.data && (
              <Badge variant="outline" className="font-mono text-xs tabular-nums">
                {count} / {MAX_DOMAINS_PER_TENANT}
              </Badge>
            )}
            {!eventsEnabled && hasPendingDomains && (
              <Tooltip>
                <TooltipTrigger asChild>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    aria-label="刷新域名验证状态"
                    disabled={domainsQuery.isFetching}
                    onClick={() => void domainsQuery.refetch()}
                    className="px-2.5"
                  >
                    <RefreshCw
                      className={cn('size-3.5', domainsQuery.isFetching && 'animate-spin')}
                    />
                  </Button>
                </TooltipTrigger>
                <TooltipContent>刷新域名验证状态</TooltipContent>
              </Tooltip>
            )}
            {addButton}
          </>
        }
      />

      {domainsQuery.isError && (
        <ErrorAlert
          message={`加载域名列表失败：${getErrorMessage(domainsQuery.error)}`}
          error={domainsQuery.error}
          onRetry={() => void domainsQuery.refetch()}
        />
      )}

      {domainsQuery.isPending ? (
        <Skeleton className="h-28 w-full rounded-2xl" />
      ) : !domainsQuery.isError && domainsQuery.data && domains.length === 0 ? (
        <EmptyState
          icon={Globe}
          illustration={<CourierCat pose="empty" />}
          title="还没有绑定自定义域名"
          description="绑定品牌域名并完成 DNS TXT 所有权校验后，即可为组织创建如 go.acme.com/launch 的品牌短链。"
          action={
            canManage ? (
              <Button size="sm" variant="highlight" onClick={() => setFormOpenOrgId(org.id)}>
                <Plus className="size-4" />
                绑定第一个域名
              </Button>
            ) : undefined
          }
        />
      ) : domainsQuery.data && domains.length > 0 ? (
        <div className="ink-box divide-y divide-border-soft overflow-hidden bg-card">
          {domains.map((dom) => {
            const meta = STATUS_META[dom.status];
            const verifying =
              (verifyDomain.isPending && verifyingId === dom.id) || awaitingVerifyIds.has(dom.id);
            const showVerifyGuide = dom.status !== 'verified';
            const dnsGuide = parseDomainDNSGuide(dom.host, dom.txt_record_host);
            return (
              <div
                key={dom.id}
                className={cn(
                  'space-y-3 px-4 py-4 transition-colors hover:bg-paper-warm/45',
                  dom.status === 'failed' && 'bg-red-50/30',
                )}
              >
                <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
                  <div className="flex min-w-0 flex-wrap items-center gap-2">
                    <Globe className="size-4 shrink-0 text-ink-secondary" />
                    <span
                      className="truncate font-mono text-sm font-bold text-ink"
                      title={dom.host}
                    >
                      {dom.host}
                    </span>
                    <Badge variant={meta.variant} className="text-xs">
                      {meta.label}
                    </Badge>
                    <span className="text-xs text-muted-foreground tabular-nums">
                      {formatNumber(dom.active_link_count)} 条活跃短链
                    </span>
                  </div>

                  {canManage && (
                    <div className="flex flex-wrap items-center gap-2">
                      <Button
                        type="button"
                        size="sm"
                        variant={dom.status === 'verified' ? 'outline' : 'highlight'}
                        disabled={verifying}
                        onClick={() => void handleVerify(dom)}
                      >
                        {verifying ? (
                          <Loader2 className="size-3.5 animate-spin" />
                        ) : (
                          <RefreshCw className="size-3.5" />
                        )}
                        {verifying
                          ? '校验中…'
                          : dom.status === 'verified'
                            ? '重新验证'
                            : '验证 DNS'}
                      </Button>
                      <Button
                        type="button"
                        size="sm"
                        variant="destructiveOutline"
                        onClick={() =>
                          setDeleteState({
                            orgId: org.id,
                            domain: dom,
                            force: dom.active_link_count > 0,
                          })
                        }
                      >
                        <Trash2 className="size-3.5" />
                        删除
                      </Button>
                    </div>
                  )}
                </div>

                {showVerifyGuide ? (
                  <div className="space-y-3 rounded-xl border border-ink/25 bg-paper-warm/65 p-3 text-xs">
                    <div className="space-y-2">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="font-semibold text-ink">
                          步骤 1 · 添加所有权验证记录（随后点击「验证 DNS」）
                        </span>
                        <Badge variant="secondary" className="font-mono text-xs">
                          记录类型：TXT
                        </Badge>
                      </div>

                      <div className="grid grid-cols-1 gap-2 md:grid-cols-2">
                        <div className="flex min-w-0 items-center justify-between gap-2 rounded-lg border border-ink/20 bg-card px-2.5 py-1.5">
                          <div className="min-w-0 space-y-0.5">
                            <div className="text-muted-foreground">主机记录（DNSPod / 阿里云）</div>
                            <div
                              className="truncate font-mono font-semibold text-ink"
                              title={dnsGuide.relativeTXTHost}
                            >
                              {dnsGuide.relativeTXTHost}
                            </div>
                            <div className="flex min-w-0 items-center gap-1 text-muted-foreground">
                              <span className="truncate" title={dnsGuide.fullTXTHost}>
                                完整域名：<span className="font-mono">{dnsGuide.fullTXTHost}</span>
                              </span>
                              <CopyButton
                                value={dnsGuide.fullTXTHost}
                                label="复制完整域名"
                                toastMessage="已复制完整 TXT 域名"
                                className="size-6 shrink-0"
                              />
                            </div>
                          </div>
                          <CopyButton
                            value={dnsGuide.relativeTXTHost}
                            label="复制主机记录"
                            toastMessage="已复制 TXT 主机记录"
                          />
                        </div>

                        <div className="flex min-w-0 items-center justify-between gap-2 rounded-lg border border-ink/20 bg-card px-2.5 py-1.5">
                          <div className="min-w-0 space-y-0.5">
                            <div className="text-muted-foreground">TXT 记录值</div>
                            <div
                              className="truncate font-mono font-semibold text-ink"
                              title={dom.verification_token}
                            >
                              {dom.verification_token}
                            </div>
                            <div className="text-muted-foreground">
                              请保留完整 <span className="font-mono">ori-verify=</span> 前缀
                            </div>
                          </div>
                          <CopyButton
                            value={dom.verification_token}
                            label="复制验证值"
                            toastMessage="已复制 TXT 记录值"
                          />
                        </div>
                      </div>

                      <p className="text-muted-foreground">
                        注意：记录类型必须选{' '}
                        <span className="font-mono font-medium text-ink">TXT</span>
                        （不要选 CNAME）；DNSPod / 阿里云 DNS
                        会自动拼接主域名，填写主机记录时请勿重复填写主域名后缀（如
                        <span className="font-mono"> .com.cn</span>{' '}
                        等多段后缀请仅填主域名之前的子域前缀）。
                      </p>
                    </div>

                    {(dom.cname_target || dnsGuide.isApex) && (
                      <div className="space-y-2 border-t border-ink/15 pt-2.5">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="font-semibold text-ink">
                            步骤 2 · 配置流量接入（用于短链跳转与自动签发 HTTPS 证书）
                          </span>
                          <Badge variant="outline" className="font-mono text-xs">
                            {dnsGuide.isApex ? '记录类型：A 或 CNAME' : '记录类型：CNAME'}
                          </Badge>
                        </div>

                        {dnsGuide.isApex ? (
                          <div className="space-y-1.5 rounded-lg border border-ink/20 bg-card px-2.5 py-2">
                            <div className="text-ink-secondary">
                              根域名主机记录填{' '}
                              <code className="font-mono font-semibold text-ink">@</code>
                              ：若服务商禁止根域名 CNAME（或与 MX/TXT 冲突），请直接添加{' '}
                              <span className="font-semibold text-ink">A 记录</span> 指向服务器公网
                              IP。
                            </div>
                            {dom.cname_target && (
                              <div className="flex flex-wrap items-center justify-between gap-2 pt-0.5">
                                <div className="min-w-0 flex-1">
                                  <span className="text-muted-foreground">
                                    支持根域 CNAME 时指向：
                                  </span>
                                  <span className="font-mono font-semibold text-ink">
                                    {dom.cname_target}
                                  </span>
                                </div>
                                <CopyButton
                                  value={dom.cname_target}
                                  label="复制 CNAME 目标"
                                  toastMessage={`已复制 ${dom.cname_target}`}
                                />
                              </div>
                            )}
                          </div>
                        ) : (
                          dom.cname_target && (
                            <div className="grid grid-cols-1 gap-2 md:grid-cols-2">
                              <div className="flex min-w-0 items-center justify-between gap-2 rounded-lg border border-ink/20 bg-card px-2.5 py-1.5">
                                <div className="min-w-0">
                                  <div className="text-muted-foreground">CNAME 主机记录</div>
                                  <div
                                    className="truncate font-mono font-semibold text-ink"
                                    title={dnsGuide.relativeTrafficHost}
                                  >
                                    {dnsGuide.relativeTrafficHost}
                                  </div>
                                </div>
                                <CopyButton
                                  value={dnsGuide.relativeTrafficHost}
                                  label="复制 CNAME 主机记录"
                                  toastMessage="已复制 CNAME 主机记录"
                                />
                              </div>
                              <div className="flex min-w-0 items-center justify-between gap-2 rounded-lg border border-ink/20 bg-card px-2.5 py-1.5">
                                <div className="min-w-0">
                                  <div className="text-muted-foreground">CNAME 记录值</div>
                                  <div
                                    className="truncate font-mono font-semibold text-ink"
                                    title={dom.cname_target}
                                  >
                                    {dom.cname_target}
                                  </div>
                                </div>
                                <CopyButton
                                  value={dom.cname_target}
                                  label="复制 CNAME 目标"
                                  toastMessage={`已复制 ${dom.cname_target}`}
                                />
                              </div>
                            </div>
                          )
                        )}
                      </div>
                    )}

                    {dom.status === 'failed' && dom.last_error && (
                      <div className="flex items-start gap-2 rounded-lg border border-stamp-red/40 bg-red-50/75 px-2.5 py-2 text-[#991b1b]">
                        <ShieldAlert className="mt-0.5 size-3.5 shrink-0" />
                        <div className="min-w-0 space-y-0.5">
                          <div className="break-all font-medium">
                            最近校验失败：{translateDomainVerifyError(dom.last_error)}
                          </div>
                          {dom.last_checked_at && (
                            <div className="text-[#991b1b]/80">
                              检查于 {formatDateTime(dom.last_checked_at)}
                            </div>
                          )}
                        </div>
                      </div>
                    )}
                  </div>
                ) : (
                  <div className="flex flex-wrap items-center gap-x-4 gap-y-1.5 text-xs text-muted-foreground">
                    {dom.verified_at && (
                      <span className="inline-flex items-center gap-1 text-ink-secondary">
                        <CheckCircle2 className="size-3.5 text-emerald-700" />
                        验证通过于 {formatRelativeTime(dom.verified_at)}
                      </span>
                    )}
                    {dnsGuide.isApex ? (
                      <span className="inline-flex items-center gap-1.5">
                        <span>
                          接入：<code className="font-mono font-semibold text-ink">@</code> → 服务器
                          A 记录
                          {dom.cname_target ? ' / CNAME' : ''}
                        </span>
                        {dom.cname_target && (
                          <>
                            <code className="font-mono font-semibold text-ink">
                              {dom.cname_target}
                            </code>
                            <CopyButton
                              value={dom.cname_target}
                              label="复制 CNAME 目标"
                              toastMessage={`已复制 ${dom.cname_target}`}
                            />
                          </>
                        )}
                      </span>
                    ) : (
                      dom.cname_target && (
                        <span className="inline-flex items-center gap-1.5">
                          <span>
                            CNAME (
                            <code className="font-mono font-semibold text-ink">
                              {dnsGuide.relativeTrafficHost}
                            </code>
                            ) →
                          </span>
                          <code className="font-mono font-semibold text-ink">
                            {dom.cname_target}
                          </code>
                          <CopyButton
                            value={dom.cname_target}
                            label="复制 CNAME 目标"
                            toastMessage={`已复制 ${dom.cname_target}`}
                          />
                        </span>
                      )
                    )}
                  </div>
                )}
              </div>
            );
          })}
        </div>
      ) : null}

      {formOpen && (
        <DomainFormDialog
          key={`create-domain-${org.id}`}
          orgId={org.id}
          open
          onOpenChange={(nextOpen) => {
            if (!nextOpen) setFormOpenOrgId(null);
          }}
          onCreated={() => {
            // 列表将通过 mutation invalidation 自动刷新
          }}
        />
      )}

      <ConfirmDialog
        open={activeDelete !== null}
        onOpenChange={(nextOpen) => {
          if (!nextOpen) setDeleteState(null);
        }}
        title={
          activeDelete
            ? activeDelete.force
              ? `强制删除自定义域名 ${activeDelete.domain.host}？`
              : `删除自定义域名 ${activeDelete.domain.host}？`
            : ''
        }
        description={
          activeDelete?.force
            ? `该域名下仍有 ${formatNumber(activeDelete.domain.active_link_count)} 条活跃短链。强制删除将解绑域名、同步把这些短链移入 30 天回收站，并立即失效公网跳转缓存。`
            : '删除后该域名将从当前组织解绑，其按需 TLS 签发资格也会同步撤销。'
        }
        confirmLabel={activeDelete?.force ? '强制删除域名' : '确认删除'}
        pending={deleteDomain.isPending}
        onConfirm={handleConfirmDelete}
      />
    </div>
  );
}
