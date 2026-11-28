/*
  将后端英文哨兵错误统一映射为面向终端用户的中文提示（前后端契约仍保持英文稳定值，方便 API 客户端程序化判断）。
*/
const EXACT_MESSAGES: Record<string, string> = {
  unauthorized: '登录状态已失效，请重新登录',
  forbidden: '你当前的角色没有执行此操作的权限',
  'not found': '目标资源不存在',
  'link not found': '短链不存在或已被删除',
  'organization not found': '组织不存在，或你已不再是该组织成员',
  'member not found': '该成员已不在当前组织中',
  'invitation not found': '该邀请记录不存在',
  'api key not found': '该 API Key 不存在',
  'webhook not found': '该 Webhook 订阅不存在',
  'webhook limit exceeded': '当前组织 Webhook 订阅数量已达上限（最多 5 条）',
  'invalid webhook url': '请输入有效的 http/https 回调地址（禁止内网、回环及非白名单端口）',
  'invalid webhook description': 'Webhook 备注不能超过 200 字节且不能包含控制字符',
  'invalid webhook events': '请至少选择一个有效的订阅事件',
  'link is banned': '该短链因触发安全风控已被平台封禁，无法修改或删除',
  'link version conflict': '该短链刚刚已被其他成员更新，请先拉取最新内容再决定是否覆盖',
  'invalid title': '标题格式无效，不能包含控制字符且最多 200 字节',
  'invalid expected_version': '版本号参数无效，请刷新页面后重试',
  'tag not found': '该标签不存在或已被删除',
  'tag name already exists': '同组织下已存在同名标签（不区分大小写）',
  'tag limit exceeded': '当前组织标签数量已达上限（最多 100 个）',
  'one or more tags not found': '部分所选标签不存在或已失效，请刷新后重试',
  'invalid tag id': '标签筛选条件无效，请刷新页面后重试',
  'invalid tag_id': '标签筛选条件无效，请刷新页面后重试',
  'invalid tag_ids': '所选标签无效或数量超过上限（最多 10 个）',
  'invalid tag_mode': '多标签匹配模式无效',
  'invalid name': '标签名称不能为空、包含控制字符或超过 50 字节',
  'invalid color': '所选标签配色不受支持',
  'link quota exceeded': '本月短链创建配额已用完，将于下月 1 日自动重置',
  'rate limit exceeded': '操作过于频繁，请稍候片刻再试',
  'organization limit exceeded': '你作为所有者创建的组织数量已达上限（最多 10 个）',
  'organization must have at least one owner': '为避免组织无人管理，至少需要保留一位所有者',
  'pending invitation already exists': '该邮箱已有待加入的邀请，请先撤销旧邀请再重新发起',
  'invitation is no longer pending': '该邀请已被接受、撤销或已过期，无法再次撤销',
  'invitation is invalid or unavailable': '该邀请链接无效、已被使用或已撤销',
  'invitation has expired': '该邀请链接已过期，请联系组织管理员重新发起',
  'invitation email does not match your verified account email':
    '当前账号的已验证邮箱与该邀请指定邮箱不一致',
  'api key already revoked': '该 API Key 此前已被吊销',
  'invalid url': '请输入有效的 http 或 https 链接地址',
  'invalid email': '请输入格式正确的邮箱地址',
  'invalid phone': '请输入包含国家区号的手机号（如 +8613800138000）',
  'invalid verification code': '验证码错误或已过期，请检查后重试',
  'otp cooldown active': '验证码发送过于频繁，请等待冷却结束后再试',
  'otp rate limit exceeded': '发码次数已达上限，请稍后再试',
  'sms provider unavailable': '短信服务暂时不可用，请稍后重试',
  'email provider unavailable': '邮件服务暂时不可用，请稍后重试',
  'invalid user name': '昵称不能为空、超过 100 字节或包含控制字符',
  'user not found': '当前用户账号不存在或已被移除',
  'identity already bound to another account':
    '该登录方式已绑定到平台内的其他账号，不能重复绑定或自动合并',
  'identity not found': '该登录凭据不存在或不属于当前账号',
  'account must keep at least one login method': '为防止账号锁死，至少需要保留一种登录方式',
  'session not found': '该设备会话已下线、过期或不存在',
  'cannot revoke current session; use logout instead':
    '不能在此踢出当前正在使用的设备，请点击右上角“退出”',
  'invalid identity id': '登录凭据编号无效',
  'invalid session id': '设备会话编号无效',
  'invalid role': '所选组织角色无效',
  'invalid organization name': '组织名称不能为空且不能超过 100 字节',
  'invalid api key name': 'API Key 名称不能超过 100 字节且不能包含控制字符',
  'invalid api key scope': '请至少选择一个有效的权限范围',
  'invalid action': '所选审计动作筛选条件无效',
  'invalid status': '所选短链状态筛选条件无效',
  'invalid q': '搜索关键词不能超过 200 字节且不能包含控制字符',
  'invalid cursor': '分页游标无效，请刷新页面后重试',
  'invalid expires_at': '过期时间格式无效，请重新选择',
  'expires_at must be in the future': '过期时间必须晚于当前时间',
  'cross-origin request rejected': '请求来源校验未通过，请刷新页面后重试',
  'request timed out': '请求超时，请检查网络后重试',
  'invalid response format': '服务返回了无法解析的响应，请刷新页面或稍后重试',
  'internal error': '服务暂时不可用，请稍后重试',
};

export function translateAPIError(raw: string, status?: number): string {
  const key = raw.trim().toLowerCase();
  if (Object.hasOwn(EXACT_MESSAGES, key)) {
    const exact = EXACT_MESSAGES[key];
    if (exact !== undefined) return exact;
  }
  if (key.includes('expires_at') && key.includes('future')) {
    return '过期时间必须晚于当前时间';
  }
  if (key.includes('invalid url') || key.includes('url is required')) {
    return '请输入有效的 http 或 https 链接地址';
  }
  if (key.includes('title:')) {
    return '标题格式无效，不能包含控制字符且最多 200 字节';
  }
  if (key.includes('invalid name:')) {
    return '标签名称不能为空、包含控制字符或超过 50 字节';
  }
  if (key.includes('invalid color:')) {
    return '所选标签配色不受支持';
  }
  if (key.includes('invalid tag_ids:')) {
    return '所选标签无效或数量超过上限（最多 10 个）';
  }
  if (key === 'failed to fetch' || key.includes('networkerror') || key.includes('load failed')) {
    return '网络连接失败，请检查网络或服务状态后重试';
  }
  if (status === 400) return '请求参数无效，请检查输入后重试';
  if (status === 401) return '登录状态已失效，请重新登录';
  if (status === 403) return '你当前的角色没有执行此操作的权限';
  if (status === 404) return '请求的资源不存在或已被移除';
  if (status === 409) return '数据版本已更新，请刷新最新内容后重试';
  if (status === 429) return '操作过于频繁，请稍候片刻再试';
  if (status !== undefined && status >= 500) return '服务暂时不可用，请稍后重试';
  return '请求失败，请稍后重试';
}
