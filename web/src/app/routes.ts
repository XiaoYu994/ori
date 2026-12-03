import { MAX_RETURN_TO_BYTES } from '@/lib/constants';
import { utf8ByteLength } from '@/lib/form-helpers';

/*
  前端路由表与类型安全的路径构造函数（Single Source of Truth）。
  路由注册（router.tsx）和所有跳转/链接（NavLink / navigate / Link）共用这一处定义，
  避免路径模板散落在多个页面里或用 pathname.split('/') 魔法下标解析路由。
*/

export const ROUTE_PATTERNS = {
  root: '/',
  login: '/login',
  onboarding: '/onboarding',
  invitationAccept: '/invitations/accept',
  accountSettings: '/settings/account',
  orgRoot: '/orgs/:orgId',
  orgOverview: '/orgs/:orgId/overview',
  orgLinks: '/orgs/:orgId/links',
  orgLinkStats: '/orgs/:orgId/links/:code',
  orgDomains: '/orgs/:orgId/domains',
  orgMembers: '/orgs/:orgId/members',
  orgAPIKeys: '/orgs/:orgId/api-keys',
  orgWebhooks: '/orgs/:orgId/webhooks',
  orgAuditLogs: '/orgs/:orgId/audit-logs',
  orgSettings: '/orgs/:orgId/settings',
} as const;

export type OrgSection =
  | 'overview'
  | 'links'
  | 'domains'
  | 'members'
  | 'api-keys'
  | 'webhooks'
  | 'audit-logs'
  | 'settings';

export const routes = {
  root: () => ROUTE_PATTERNS.root,
  login: (returnTo?: string) => {
    if (
      !returnTo ||
      returnTo === '/' ||
      returnTo === ROUTE_PATTERNS.login ||
      returnTo.startsWith(`${ROUTE_PATTERNS.login}/`) ||
      returnTo.startsWith(`${ROUTE_PATTERNS.login}?`) ||
      returnTo.startsWith(`${ROUTE_PATTERNS.login}#`) ||
      utf8ByteLength(returnTo) > MAX_RETURN_TO_BYTES
    ) {
      return ROUTE_PATTERNS.login;
    }
    return `${ROUTE_PATTERNS.login}?return_to=${encodeURIComponent(returnTo)}`;
  },
  onboarding: () => ROUTE_PATTERNS.onboarding,
  accountSettings: () => ROUTE_PATTERNS.accountSettings,
  invitationAccept: (token?: string) =>
    token
      ? `${ROUTE_PATTERNS.invitationAccept}?token=${encodeURIComponent(token)}`
      : ROUTE_PATTERNS.invitationAccept,
  orgSection: (orgId: number, section: OrgSection = 'links') => `/orgs/${orgId}/${section}`,
  orgOverview: (orgId: number) => `/orgs/${orgId}/overview`,
  orgLinks: (orgId: number) => `/orgs/${orgId}/links`,
  linkStats: (orgId: number, code: string, opts?: { domainId?: number; tab?: 'history' }) => {
    const params = new URLSearchParams();
    if (opts?.domainId !== undefined) params.set('domain_id', String(opts.domainId));
    if (opts?.tab === 'history') params.set('tab', 'history');
    const qs = params.toString();
    return `/orgs/${orgId}/links/${encodeURIComponent(code)}${qs ? `?${qs}` : ''}`;
  },
  orgDomains: (orgId: number) => `/orgs/${orgId}/domains`,
  orgMembers: (orgId: number) => `/orgs/${orgId}/members`,
  orgAPIKeys: (orgId: number) => `/orgs/${orgId}/api-keys`,
  orgWebhooks: (orgId: number) => `/orgs/${orgId}/webhooks`,
  orgAuditLogs: (orgId: number) => `/orgs/${orgId}/audit-logs`,
  orgSettings: (orgId: number) => `/orgs/${orgId}/settings`,
} as const;
