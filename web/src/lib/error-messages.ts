import type { components } from './openapi.generated';

export type ErrorCode = components['schemas']['ErrorCode'];

/*
  通过 api/openapi.yaml 生成的 ErrorCode 编译期穷举映射表。
  后端新增错误码时若前端漏填，tsc --noEmit 会立即报错拦截，避免依赖英文文案字符串匹配。
*/
export const ERROR_CODE_MESSAGES: Record<ErrorCode, string> = {
  ANALYTICS_DISABLED: '当前组织暂未开启访问统计功能',
  API_KEY_NOT_FOUND: '该 API Key 不存在',
  API_KEY_REVOKED: '该 API Key 此前已被吊销',
  AUTHENTICATION_FAILED: '身份验证失败，请重新登录',
  CANNOT_REVOKE_CURRENT_SESSION: '不能在此踢出当前正在使用的设备，请点击右上角“退出”',
  CONFLICT: '请求冲突，请刷新页面后重试',
  CSRF_REJECTED: '请求来源校验未通过，请刷新页面后重试',
  DEMO_SANDBOX_RESTRICTED:
    '演示沙盒仅允许创建指向示例白名单站点的短链，且暂不支持修改账号凭据或外部配置',
  DOMAIN_CONFLICT: '该域名已被其他组织绑定，请更换或联系原组织解绑',
  DOMAIN_IN_USE: '该域名下仍有活跃短链，如需删除请先确认强制解绑并级联清理',
  DOMAIN_LIMIT_EXCEEDED: '当前组织绑定的自定义域名数量已达上限',
  DOMAIN_NOT_FOUND: '该自定义域名不存在或已被删除',
  DOMAIN_NOT_VERIFIED: '该域名尚未完成 DNS TXT 所有权验证，暂时无法用于创建短链',
  DOMAIN_RESERVED: '该域名为平台保留域名，不能绑定为自定义品牌域名',
  FORBIDDEN: '你当前的角色没有执行此操作的权限',
  IDEMPOTENCY_IN_PROGRESS: '相同请求正在处理中，请稍候切勿重复提交',
  IDEMPOTENCY_KEY_REUSED: '该幂等请求已绑定其他提交内容，请修改后重试',
  IDENTITY_ALREADY_BOUND: '该登录方式已绑定到平台内的其他账号，不能重复绑定或自动合并',
  IDENTITY_NOT_FOUND: '该登录凭据不存在或不属于当前账号',
  IMPORT_ACTIVE_LIMIT_EXCEEDED:
    '同时进行的批量导入任务数量已达上限（最多 3 个），请等待当前任务完成后再试',
  IMPORT_JOB_NOT_FOUND: '该批量导入任务不存在或已过期清理',
  IMPORT_ROW_LIMIT_EXCEEDED: '单次 CSV 最多支持导入 5000 条短链，请拆分后分批上传',
  INTERNAL_ERROR: '服务暂时不可用，请稍后重试',
  INVALID_API_KEY_NAME: 'API Key 名称不能超过 100 字节且不能包含控制字符',
  INVALID_API_KEY_SCOPE: '请至少选择一个有效的权限范围',
  INVALID_CODE: '自定义短码格式无效（支持 3～64 位字母、数字、连字符或下划线，且不能使用保留词）',
  INVALID_DOMAIN_HOST: '请输入合法的自定义域名主机名（如 go.example.com）',
  INVALID_DOMAIN_ID: '所选域名编号无效',
  INVALID_EMAIL: '请输入格式正确的邮箱地址',
  INVALID_EXPECTED_VERSION: '版本号参数无效，请刷新页面后重试',
  INVALID_EXPIRES_AT: '过期时间无效或早于当前时间，请重新选择',
  INVALID_EXTERNAL_IDENTITY: '外部身份信息无效，无法完成登录或绑定',
  INVALID_IDEMPOTENCY_KEY: '请求幂等标识无效，请刷新页面后重试',
  INVALID_IMPORT_CSV:
    'CSV 文件格式、编码或表头无效，请核对模板要求（须为 UTF-8 编码且包含 url 列）',
  INVALID_LOGIN_STATE: '登录状态已失效，请重新发起登录',
  INVALID_ORG_HEADER: '请先选择有效的当前组织',
  INVALID_ORG_NAME: '组织名称不能为空且不能超过 100 字节',
  INVALID_PHONE: '请输入包含国家区号的手机号（如 +8613800138000）',
  INVALID_REQUEST: '请求参数无效，请检查输入后重试',
  INVALID_RETURN_TO: '登录回调跳转地址不合法',
  INVALID_ROLE: '所选组织角色无效',
  INVALID_TAG_COLOR: '所选标签配色不受支持',
  INVALID_TAG_IDS: '所选标签不存在、无效或数量超过上限（最多 10 个）',
  INVALID_TAG_NAME: '标签名称不能为空、包含控制字符或超过 50 字节',
  INVALID_TITLE: '标题格式无效，不能包含控制字符且最多 200 字节',
  INVALID_URL: '请输入有效的 http 或 https 链接地址',
  INVALID_USER_NAME: '昵称不能为空、超过 100 字节或包含控制字符',
  INVALID_WEBHOOK_DESCRIPTION: 'Webhook 备注不能超过 200 字节且不能包含控制字符',
  INVALID_WEBHOOK_EVENTS: '请至少选择一个有效的订阅事件',
  INVALID_WEBHOOK_URL: '请输入有效的 http/https 回调地址（禁止内网、回环及非白名单端口）',
  INVITATION_EMAIL_MISMATCH: '当前账号的已验证邮箱与该邀请指定邮箱不一致',
  INVITATION_EXPIRED: '该邀请链接已过期，请联系组织管理员重新发起',
  INVITATION_INVALID: '该邀请链接无效、已被使用或已撤销',
  INVITATION_NOT_FOUND: '该邀请记录不存在',
  INVITATION_NOT_PENDING: '该邀请已被接受、撤销或已过期，无法再次撤销',
  INVITATION_PENDING: '该邮箱已有待加入的邀请，请先撤销旧邀请再重新发起',
  LAST_IDENTITY_REQUIRED: '为防止账号锁死，至少需要保留一种登录方式',
  LAST_OWNER_REQUIRED: '为避免组织无人管理，至少需要保留一位所有者',
  LINK_BANNED: '该短链因触发安全风控已被平台封禁，无法修改或删除',
  LINK_CODE_AMBIGUOUS: '该短码同时存在于多个域名下，请指定 domain_id 后重试',
  LINK_CODE_CONFLICT: '该自定义短码在目标域名下已被占用，请更换后再试',
  LINK_NOT_FOUND: '短链不存在或已被删除',
  LINK_QUOTA_EXCEEDED: '本月短链创建配额已用完，将于下月 1 日自动重置',
  LINK_VERSION_CONFLICT: '该短链刚刚已被其他成员更新，请先拉取最新内容再决定是否覆盖',
  MEMBER_FORBIDDEN: '当前角色无权操作该成员',
  MEMBER_NOT_FOUND: '该成员已不在当前组织中',
  METHOD_NOT_ALLOWED: '不支持的请求方式',
  MISSING_AUTHORIZATION_CODE: '缺少第三方授权码，请重新发起登录',
  NOT_FOUND: '目标资源不存在',
  OTP_COOLDOWN: '验证码发送过于频繁，请等待冷却结束后再试',
  OTP_INVALID: '验证码错误或已过期，请检查后重试',
  OTP_RATE_LIMITED: '发码次数已达上限，请稍后再试',
  ORG_LIMIT_EXCEEDED: '你作为所有者创建的组织数量已达上限（最多 10 个）',
  ORG_NOT_FOUND: '组织不存在，或你已不再是该组织成员',
  PAYLOAD_TOO_LARGE: '提交内容过长，请精简后再试',
  PROVIDER_UNAVAILABLE: '外部验证或通知服务暂时不可用，请稍后重试',
  RATE_LIMIT_EXCEEDED: '操作过于频繁，请稍候片刻再试',
  REGISTRATION_CLOSED: '当前暂未开放公开注册，仅限已有账号或受邀用户使用',
  REQUEST_TIMEOUT: '请求超时，请检查网络后重试',
  SERVICE_OVERLOADED: '当前访问人数较多，请稍后再试',
  SESSION_NOT_FOUND: '该设备会话已下线、过期或不存在',
  TAG_CONFLICT: '同组织下已存在同名标签（不区分大小写）',
  TAG_LIMIT_EXCEEDED: '当前组织标签数量已达上限（最多 100 个）',
  TAG_NOT_FOUND: '该标签不存在或已被删除',
  UNAUTHORIZED: '登录状态已失效，请重新登录',
  WEBHOOK_LIMIT_EXCEEDED: '当前组织 Webhook 订阅数量已达上限（最多 5 条）',
  WEBHOOK_NOT_FOUND: '该 Webhook 订阅不存在',
};

export function isKnownErrorCode(code: string | undefined): code is ErrorCode {
  return code !== undefined && Object.hasOwn(ERROR_CODE_MESSAGES, code);
}

const DOMAIN_VERIFY_ERROR_PATTERNS: ReadonlyArray<{
  pattern: RegExp;
  format: (host: string) => string;
}> = [
  {
    pattern: /^dns txt lookup timed out for (.+)$/i,
    format: (host) => `查询 ${host} 的 DNS TXT 记录超时，请稍后重试`,
  },
  {
    pattern: /^dns txt record not found for (.+)$/i,
    format: (host) => `未查到 ${host} 的 DNS TXT 记录，请确认解析已添加并等待生效`,
  },
  {
    pattern: /^no dns txt record found on (.+)$/i,
    format: (host) => `未在 ${host} 查到任何 DNS TXT 记录，请确认解析已添加并等待生效`,
  },
  {
    pattern: /^dns txt record on (.+) did not match verification token$/i,
    format: (host) =>
      `${host} 的 DNS TXT 记录值与当前校验令牌不匹配，请核对是否保留完整 ori-verify= 前缀`,
  },
  {
    pattern: /^dns txt lookup failed for (.+)$/i,
    format: (host) => `查询 ${host} 的 DNS TXT 记录失败，请检查域名 DNS 配置后重试`,
  },
];

/*
  将后端 domain.verify worker / 仓储写入的英文校验诊断映射为面向用户的清晰中文，
  避免在控制台中裸露英文内部诊断；未知格式统一回退到通用中文提示。
*/
export function translateDomainVerifyError(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) {
    return '域名 DNS TXT 校验失败，请确认解析记录配置正确后重试';
  }
  const normalized = trimmed.toLowerCase();
  if (normalized === 'domain is already verified by another organization') {
    return '该域名已被其他组织验证绑定，无法重复验证';
  }
  for (const { pattern, format } of DOMAIN_VERIFY_ERROR_PATTERNS) {
    const match = trimmed.match(pattern);
    const host = match?.[1]?.trim();
    if (host) {
      return format(host);
    }
  }
  return '域名 DNS TXT 校验失败，请确认解析记录配置正确后重试';
}

export function translateAPIError(raw: string, status?: number, code?: string): string {
  const normalized = raw.trim().toLowerCase();
  if (code === 'DEMO_SANDBOX_RESTRICTED') {
    if (normalized === 'built-in demo organization cannot be deleted') {
      return '内置演示组织不可解散';
    }
    return ERROR_CODE_MESSAGES.DEMO_SANDBOX_RESTRICTED;
  }
  if (isKnownErrorCode(code)) {
    return ERROR_CODE_MESSAGES[code];
  }
  if (normalized === 'invalid response format') {
    return '服务返回了无法解析的响应，请刷新页面或稍后重试';
  }
  if (
    normalized === 'failed to fetch' ||
    normalized.includes('networkerror') ||
    normalized.includes('load failed')
  ) {
    return '网络连接失败，请检查网络或服务状态后重试';
  }
  if (normalized === 'import job timed out') {
    return '批量导入任务执行超时，请拆分文件或稍后重试';
  }
  if (normalized === 'invalid import csv' || normalized.startsWith('invalid import csv:')) {
    return ERROR_CODE_MESSAGES.INVALID_IMPORT_CSV;
  }
  if (
    normalized === 'import csv row limit exceeded' ||
    normalized.startsWith('import csv row limit exceeded:')
  ) {
    return ERROR_CODE_MESSAGES.IMPORT_ROW_LIMIT_EXCEEDED;
  }
  if (normalized === 'tenant not found' || normalized.includes('tenant not found')) {
    return ERROR_CODE_MESSAGES.ORG_NOT_FOUND;
  }
  if (
    normalized.includes('context deadline exceeded') ||
    normalized.includes('deadline exceeded')
  ) {
    return '任务执行超时，请稍后重试';
  }
  if (status === 400) return '请求参数无效，请检查输入后重试';
  if (status === 401) return '登录状态已失效，请重新登录';
  if (status === 403) return '你当前的角色没有执行此操作的权限';
  if (status === 404) return '请求的资源不存在或已被移除';
  if (status === 409) return '数据版本已更新，请刷新最新内容后重试';
  if (status === 422) return '提交内容与已有幂等请求不一致，请刷新页面后重试';
  if (status === 429) return '操作过于频繁，请稍候片刻再试';
  if (status !== undefined && status >= 500) return '服务暂时不可用，请稍后重试';
  return '请求失败，请稍后重试';
}
