import { type BadgeProps } from '@/components/ui/badge';
import { type Role } from '@/features/auth/api';
import { ROLE_LABELS } from '@/features/auth/permissions';
import { formatRelativeTime } from '@/lib/format';
import type {
  AuditAction,
  AuditActorKind,
  AuditEvent,
  AuditMetaFilterKey,
  AuditTargetType,
  AuditTimeRange,
} from './api';

export const ACTION_META: Record<AuditAction, { label: string; variant: BadgeProps['variant'] }> = {
  'org.create': { label: '创建组织', variant: 'success' },
  'org.update': { label: '重命名组织', variant: 'outline' },
  'org.delete': { label: '解散组织', variant: 'destructive' },
  'tenant.limits_update': { label: '调整配额限流', variant: 'secondary' },
  'link.create': { label: '创建短链', variant: 'success' },
  'link.update': { label: '修改短链', variant: 'outline' },
  'link.delete': { label: '删除短链', variant: 'destructive' },
  'link.restore': { label: '恢复短链', variant: 'success' },
  'link.purge': { label: '彻底删除短链', variant: 'destructive' },
  'link.ban': { label: '封禁短链', variant: 'destructive' },
  'link.unban': { label: '解封短链', variant: 'success' },
  'link.bulk_import': { label: 'CSV 批量导入', variant: 'secondary' },
  'tag.create': { label: '创建标签', variant: 'success' },
  'tag.update': { label: '更新标签', variant: 'outline' },
  'tag.delete': { label: '删除标签', variant: 'destructive' },
  'member.role_update': { label: '变更成员角色', variant: 'secondary' },
  'member.remove': { label: '移出成员', variant: 'destructive' },
  'member.leave': { label: '成员退出组织', variant: 'outline' },
  'invitation.create': { label: '发起邀请', variant: 'outline' },
  'invitation.revoke': { label: '撤销邀请', variant: 'destructive' },
  'invitation.redeem': { label: '接受邀请', variant: 'success' },
  'apikey.issue': { label: '创建 API Key', variant: 'success' },
  'apikey.revoke': { label: '吊销 API Key', variant: 'destructive' },
  'webhook.create': { label: '创建 Webhook', variant: 'success' },
  'webhook.update': { label: '更新 Webhook', variant: 'outline' },
  'webhook.delete': { label: '删除 Webhook', variant: 'destructive' },
  'webhook.rotate_secret': { label: '更换 Webhook 密钥', variant: 'secondary' },
  'webhook.test': { label: '发送 Webhook 测试', variant: 'outline' },
  'webhook.auto_disable': { label: '自动暂停 Webhook', variant: 'destructive' },
  'domain.create': { label: '添加域名', variant: 'success' },
  'domain.verify': { label: '验证域名', variant: 'secondary' },
  'domain.delete': { label: '删除域名', variant: 'destructive' },
};

export const LINK_ACTIONS: readonly AuditAction[] = [
  'link.create',
  'link.update',
  'link.delete',
  'link.restore',
  'link.purge',
  'link.ban',
  'link.unban',
];

export const ACTION_GROUPS: ReadonlyArray<{ label: string; actions: AuditAction[] }> = [
  {
    label: '短链管理',
    actions: [...LINK_ACTIONS, 'link.bulk_import', 'tag.create', 'tag.update', 'tag.delete'],
  },
  {
    label: '成员与邀请',
    actions: [
      'member.role_update',
      'member.remove',
      'invitation.create',
      'invitation.revoke',
      'invitation.redeem',
    ],
  },
  {
    label: 'API Keys',
    actions: ['apikey.issue', 'apikey.revoke'],
  },
  {
    label: 'Webhooks',
    actions: [
      'webhook.create',
      'webhook.update',
      'webhook.delete',
      'webhook.rotate_secret',
      'webhook.test',
      'webhook.auto_disable',
    ],
  },
  {
    label: '自定义域名',
    actions: ['domain.create', 'domain.verify', 'domain.delete'],
  },
  {
    label: '组织与配额',
    actions: ['org.create', 'org.update', 'org.delete', 'member.leave', 'tenant.limits_update'],
  },
];

export const TARGET_TYPE_LABELS: Record<AuditTargetType, string> = {
  org: '组织',
  link: '短链',
  import_job: '导入任务',
  tag: '标签',
  member: '成员',
  invitation: '邀请',
  api_key: 'API Key',
  webhook: 'Webhook',
  domain: '域名',
};

export const TARGET_TYPES: readonly AuditTargetType[] = [
  'link',
  'import_job',
  'tag',
  'domain',
  'member',
  'invitation',
  'api_key',
  'webhook',
  'org',
];

export const META_FILTER_KEY_LABELS: Record<AuditMetaFilterKey, string> = {
  url: '目标地址',
  previous_url: '变更前地址',
  reason: '原因',
  source: '来源',
  email: '邮箱',
  role: '角色',
  delivery_id: '投递编号',
  disabled_reason: '停用原因',
  host: '域名',
};

export const META_FILTER_KEYS: readonly AuditMetaFilterKey[] = [
  'previous_url',
  'url',
  'host',
  'reason',
  'source',
  'email',
  'role',
  'delivery_id',
  'disabled_reason',
];

const METADATA_KEY_LABELS: Record<string, string> = {
  name: '名称',
  previous_name: '原名称',
  color: '标签配色',
  tag_ids: '关联标签 ID',
  tag_id: '标签编号',
  email: '邮箱',
  role: '角色',
  mode: '邀请方式',
  method: '兑现途径',
  already_member: '原本已是成员',
  reason: '原因',
  source: '来源',
  previous_reason: '原封禁原因',
  previous_source: '原封禁来源',
  previous_url: '变更前地址',
  url: '目标地址',
  title: '标题备注',
  version: '版本号',
  soft: '移入回收站',
  trigger: '清理触发方式',
  restored_from_trash: '从回收站拉回封禁',
  disabled: '已停用',
  enabled: '已启用',
  scopes: '权限范围',
  fields: '变更字段',
  events: '订阅事件',
  secret_prefix: '密钥前缀',
  description: '备注',
  delivery_id: '投递编号',
  job_id: '任务编号',
  consecutive_failures: '连续失败次数',
  disabled_reason: '停用原因',
  expires_at: '过期时间',
  clear_expires_at: '清空过期时间',
  external_id: '外部编号',
  import_job_id: '导入任务 ID',
  filename: '导入文件名',
  status: '执行状态',
  total_rows: '总行数',
  processed_rows: '已处理行数',
  succeeded_rows: '成功行数',
  failed_rows: '失败行数',
  error_message: '失败原因',
  bulk: '批量操作',
  domain_id: '域名编号',
  host: '域名',
};

const CONSUMED_DIFF_KEYS = new Set([
  'link_id',
  'previous_role',
  'new_role',
  'previous_link_quota',
  'link_quota',
  'previous_rate_limit_per_second',
  'rate_limit_per_second',
]);

export const ACTOR_KIND_LABELS: Record<AuditActorKind, string> = {
  user: '成员用户',
  api_key: 'API Key',
  operator: '平台管理员',
  system: '后台系统',
};

export const ACTOR_KINDS: readonly AuditActorKind[] = ['user', 'api_key', 'operator', 'system'];

export function actorLabel(ev: AuditEvent): string {
  switch (ev.actor_kind) {
    case 'user':
      return ev.actor_name || ev.actor_email || (ev.actor_id ? `用户 #${ev.actor_id}` : '用户');
    case 'api_key':
      if (ev.actor_name) {
        return ev.actor_id ? `${ev.actor_name} (#${ev.actor_id})` : ev.actor_name;
      }
      return ev.actor_id ? `API Key #${ev.actor_id}` : 'API Key';
    case 'operator':
      return '平台管理员';
    case 'system':
      return ev.action === 'link.ban' ? '安全风控系统' : '后台系统';
    default:
      return ev.actor_kind;
  }
}

function formatMetadataValue(value: unknown): string {
  if (Array.isArray(value)) {
    return value.map((item) => formatMetadataValue(item)).join(', ');
  }
  if (typeof value === 'boolean') {
    return value ? '是' : '否';
  }
  if (value === null || value === undefined) {
    return '—';
  }
  if (typeof value === 'object') {
    return JSON.stringify(value);
  }
  return String(value);
}

function formatRoleValue(val: unknown): string {
  if (typeof val === 'string' && Object.hasOwn(ROLE_LABELS, val)) {
    return ROLE_LABELS[val as Role];
  }
  return formatMetadataValue(val);
}

const BAN_REASON_VALUE_LABELS: Record<string, string> = {
  phishing: '钓鱼风险',
  malware: '恶意软件',
  adult: '违规色情',
  gambling: '涉赌风险',
  drugs: '违禁药品',
  spam: '垃圾推广',
  other: '违规内容',
};

const BAN_SOURCE_VALUE_LABELS: Record<string, string> = {
  operator: '平台人工',
  risk: '自动风控',
};

const METADATA_ENUM_LABELS: Record<string, Record<string, string>> = {
  reason: {
    ...BAN_REASON_VALUE_LABELS,
    stale_timeout: '任务超时中止',
  },
  previous_reason: BAN_REASON_VALUE_LABELS,
  source: BAN_SOURCE_VALUE_LABELS,
  previous_source: BAN_SOURCE_VALUE_LABELS,
  trigger: {
    manual: '手动彻底删除',
    retention: '回收站过期清理',
  },
  status: {
    completed: '已完成',
    failed: '失败',
  },
  mode: {
    email: '指定邮箱',
    link: '直兑链接',
  },
  method: {
    link: '直兑链接',
    email_login: '已验证邮箱登录',
  },
  disabled_reason: {
    manual: '手动停用',
    consecutive_failures: '连续失败自动暂停',
  },
};

function formatMetadataEntryValue(key: string, val: unknown): string {
  if (key === 'role') {
    return formatRoleValue(val);
  }
  if (typeof val === 'string' && Object.hasOwn(METADATA_ENUM_LABELS, key)) {
    const dict = METADATA_ENUM_LABELS[key];
    if (dict && Object.hasOwn(dict, val)) {
      const mapped = dict[val];
      if (mapped !== undefined) return mapped;
    }
  }
  return formatMetadataValue(val);
}

export function formatClockTime(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return formatRelativeTime(iso);
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`;
}

export interface MetadataChip {
  key: string;
  label: string;
  value: string;
  isDiff?: boolean;
}

export function metadataEntries(metadata: Record<string, unknown>): MetadataChip[] {
  const chips: MetadataChip[] = [];

  if (
    typeof metadata.previous_url === 'string' &&
    metadata.previous_url !== '' &&
    typeof metadata.url === 'string' &&
    metadata.url !== ''
  ) {
    chips.push({
      key: 'diff-url',
      label: '目标地址变更',
      value: `${metadata.previous_url} → ${metadata.url}`,
      isDiff: true,
    });
  }

  if (metadata.previous_role !== undefined && metadata.new_role !== undefined) {
    chips.push({
      key: 'diff-role',
      label: '角色变更',
      value: `${formatRoleValue(metadata.previous_role)} → ${formatRoleValue(metadata.new_role)}`,
      isDiff: true,
    });
  }

  if (metadata.link_quota !== undefined) {
    const prev = metadata.previous_link_quota;
    chips.push({
      key: 'diff-quota',
      label: '月度配额',
      value:
        prev !== undefined
          ? `${formatMetadataValue(prev)} → ${formatMetadataValue(metadata.link_quota)}`
          : formatMetadataValue(metadata.link_quota),
      isDiff: prev !== undefined,
    });
  }

  if (metadata.rate_limit_per_second !== undefined) {
    const prev = metadata.previous_rate_limit_per_second;
    chips.push({
      key: 'diff-rate',
      label: '每秒限流',
      value:
        prev !== undefined
          ? `${formatMetadataValue(prev)} → ${formatMetadataValue(metadata.rate_limit_per_second)}`
          : formatMetadataValue(metadata.rate_limit_per_second),
      isDiff: prev !== undefined,
    });
  }

  const consumedURLDiff =
    typeof metadata.previous_url === 'string' &&
    metadata.previous_url !== '' &&
    typeof metadata.url === 'string' &&
    metadata.url !== '';

  for (const [key, val] of Object.entries(metadata)) {
    if (CONSUMED_DIFF_KEYS.has(key)) continue;
    if (consumedURLDiff && (key === 'previous_url' || key === 'url')) continue;
    if (val === null || val === undefined || val === '') continue;
    chips.push({
      key,
      label: METADATA_KEY_LABELS[key] ?? key,
      value: formatMetadataEntryValue(key, val),
    });
  }

  return chips;
}

export function dateGroupLabel(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '历史记录';
  const now = new Date();
  const sameDay = (a: Date, b: Date) =>
    a.getFullYear() === b.getFullYear() &&
    a.getMonth() === b.getMonth() &&
    a.getDate() === b.getDate();
  if (sameDay(d, now)) return '今天';
  const yesterday = new Date(now);
  yesterday.setDate(now.getDate() - 1);
  if (sameDay(d, yesterday)) return '昨天';
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}

export function isAuditAction(raw: string | null): raw is AuditAction {
  return Boolean(raw && Object.hasOwn(ACTION_META, raw));
}

export function isAuditActorKind(raw: string | null): raw is AuditActorKind {
  return Boolean(raw && Object.hasOwn(ACTOR_KIND_LABELS, raw));
}

export function isAuditTargetType(raw: string | null): raw is AuditTargetType {
  return Boolean(raw && Object.hasOwn(TARGET_TYPE_LABELS, raw));
}

export function isAuditMetaFilterKey(raw: string | null): raw is AuditMetaFilterKey {
  return Boolean(raw && Object.hasOwn(META_FILTER_KEY_LABELS, raw));
}

export function isAuditTimeRange(raw: string | null): raw is AuditTimeRange {
  return raw === '7d' || raw === '30d' || raw === '90d' || raw === '180d' || raw === 'custom';
}
