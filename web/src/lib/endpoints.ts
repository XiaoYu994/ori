/*
  后端 HTTP API 端点集中注册表（Single Source of Truth）。
  - 统一收口版本前缀 /api/v1，未来演进到 /api/v2 或调整单个端点时只改这一处；
  - 页面组件与业务模块一律通过 ENDPOINTS 引用路径，禁止直接手写 "/api/..." 字面量。
*/

export const API_V1_PREFIX = '/api/v1' as const;

const v1 = (path: string) => `${API_V1_PREFIX}${path}`;

const withDomainQuery = (path: string, domainId?: number) =>
  domainId !== undefined ? `${path}?domain_id=${domainId}` : path;

export const ENDPOINTS = {
  capabilities: v1('/capabilities'),
  auth: {
    me: v1('/me'),
    logout: v1('/auth/logout'),
    demoLogin: v1('/auth/demo/login'),
    redirectLogin: (loginUrl: string, returnTo: string) =>
      `${loginUrl}?return_to=${encodeURIComponent(returnTo)}`,
  },
  account: {
    profile: v1('/account/profile'),
    identities: v1('/account/identities'),
    identityDetail: (id: number) => v1(`/account/identities/${id}`),
    sessions: v1('/account/sessions'),
    sessionDetail: (id: number) => v1(`/account/sessions/${id}`),
  },
  orgs: {
    listCreate: v1('/orgs'),
    current: v1('/org'),
    leave: v1('/org/leave'),
  },
  links: {
    listCreate: v1('/links'),
    fetchTitle: v1('/links/fetch-title'),
    bulk: v1('/links/bulk'),
    export: v1('/links/export'),
    detail: (code: string, domainId?: number) =>
      withDomainQuery(v1(`/links/${encodeURIComponent(code)}`), domainId),
    restore: (code: string, domainId?: number) =>
      withDomainQuery(v1(`/links/${encodeURIComponent(code)}/restore`), domainId),
    permanentDelete: (code: string, domainId?: number) =>
      withDomainQuery(v1(`/links/${encodeURIComponent(code)}/permanent`), domainId),
    stats: (code: string) => v1(`/links/${encodeURIComponent(code)}/stats`),
  },
  domains: {
    listCreate: v1('/domains'),
    verify: (id: number) => v1(`/domains/${id}/verify`),
    detail: (id: number, force?: boolean) =>
      force ? v1(`/domains/${id}?force=true`) : v1(`/domains/${id}`),
  },
  linkImports: {
    listCreate: v1('/link-imports'),
    detail: (id: number) => v1(`/link-imports/${id}`),
    errors: (id: number) => v1(`/link-imports/${id}/errors`),
    errorsCSV: (id: number) => v1(`/link-imports/${id}/errors.csv`),
  },
  analytics: {
    overview: v1('/analytics/overview'),
  },
  tags: {
    listCreate: v1('/tags'),
    detail: (id: number) => v1(`/tags/${id}`),
  },
  members: {
    list: v1('/members'),
    detail: (userId: number) => v1(`/members/${userId}`),
  },
  invitations: {
    listCreate: v1('/invitations'),
    detail: (id: number) => v1(`/invitations/${id}`),
    preview: v1('/invitations/preview'),
    accept: v1('/invitations/accept'),
  },
  apiKeys: {
    listCreate: v1('/api-keys'),
    detail: (id: number) => v1(`/api-keys/${id}`),
  },
  webhooks: {
    listCreate: v1('/webhooks'),
    detail: (id: number) => v1(`/webhooks/${id}`),
    rotateSecret: (id: number) => v1(`/webhooks/${id}/rotate-secret`),
    test: (id: number) => v1(`/webhooks/${id}/test`),
    deliveries: (id: number) => v1(`/webhooks/${id}/deliveries`),
  },
  auditLogs: {
    list: v1('/audit-logs'),
    export: v1('/audit-logs/export'),
  },
  events: v1('/events'),
  mcp: v1('/mcp'),
} as const;
