package console

import (
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"ori/internal/platform/httpx"
)

// DemoSandboxOptions 定义公开演示沙盒的受控组织、演示账号与允许创建跳转的目标域名白名单。
type DemoSandboxOptions struct {
	OrgExternalIDs     []string
	UserEmails         []string
	AllowedTargetHosts []string
}

/*
DemoSandboxPolicy 集中收口公开演示沙盒（DEMO_MODE=true）的安全边界（单一事实来源）：
1. 按 tenant.external_id 识别内置演示组织，按规范化邮箱识别内置演示账号；
2. 限制演示组织内创建/修改/导入/抓取标题的目标 URL 必须命中受信展示域名白名单；
3. 供各业务模块在写操作入口阻断演示沙盒越权行为（自建非演示组织、绑自定义域名、对外发邀请、绑/解绑登录凭据、配外部 Webhook）。
所有读方法对 nil 接收者安全，未启用演示沙盒时退化为零开销空操作。
*/
type DemoSandboxPolicy struct {
	orgExternalIDs map[string]struct{}
	userEmails     map[string]struct{}
	allowedHosts   []string
	allowedHostSet map[string]struct{}
}

// NewDemoSandboxPolicy 规范化并构造不可变演示沙盒策略快照。
func NewDemoSandboxPolicy(opts DemoSandboxOptions) *DemoSandboxPolicy {
	orgs := make(map[string]struct{}, len(opts.OrgExternalIDs))
	for _, id := range opts.OrgExternalIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			orgs[trimmed] = struct{}{}
		}
	}
	emails := make(map[string]struct{}, len(opts.UserEmails))
	for _, raw := range opts.UserEmails {
		if norm := strings.ToLower(strings.TrimSpace(raw)); norm != "" {
			emails[norm] = struct{}{}
		}
	}
	hosts := NormalizeSandboxHosts(opts.AllowedTargetHosts)
	hostSet := make(map[string]struct{}, len(hosts))
	for _, h := range hosts {
		hostSet[h] = struct{}{}
	}
	return &DemoSandboxPolicy{
		orgExternalIDs: orgs,
		userEmails:     emails,
		allowedHosts:   hosts,
		allowedHostSet: hostSet,
	}
}

// NormalizeSandboxHosts 规范化、去重并升序排列允许作为演示目标的域名白名单（拒绝单段顶级域与非法字符）。
func NormalizeSandboxHosts(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		norm := normalizeSandboxHost(item)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	slices.Sort(out)
	return out
}

func normalizeSandboxHost(raw string) string {
	host := strings.ToLower(strings.TrimSpace(raw))
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return ""
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.String()
	}
	if strings.Contains(host, ":") || !strings.Contains(host, ".") || strings.HasPrefix(host, ".") || strings.Contains(host, "..") || strings.ContainsAny(host, "/?@\\ \t\r\n") {
		return ""
	}
	return host
}

// IsDemoOrg 报告给定 external_id 是否属于受控演示组织。
func (p *DemoSandboxPolicy) IsDemoOrg(externalID string) bool {
	if p == nil || len(p.orgExternalIDs) == 0 {
		return false
	}
	_, ok := p.orgExternalIDs[strings.TrimSpace(externalID)]
	return ok
}

// IsDemoUser 报告给定邮箱是否属于受控演示账号。
func (p *DemoSandboxPolicy) IsDemoUser(email string) bool {
	if p == nil || len(p.userEmails) == 0 {
		return false
	}
	_, ok := p.userEmails[strings.ToLower(strings.TrimSpace(email))]
	return ok
}

// AllowedHosts 返回当前沙盒允许的目标域名白名单副本（升序）。
func (p *DemoSandboxPolicy) AllowedHosts() []string {
	if p == nil || len(p.allowedHosts) == 0 {
		return nil
	}
	return slices.Clone(p.allowedHosts)
}

// AllowsTargetURL 报告目标 URL 的主机名是否命中演示沙盒白名单（精确匹配或按点分层匹配父域，永不匹配单段顶级域）。
func (p *DemoSandboxPolicy) AllowsTargetURL(rawURL string) bool {
	if p == nil || len(p.allowedHostSet) == 0 {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := normalizeSandboxHost(u.Hostname())
	if host == "" {
		return false
	}
	if _, ok := p.allowedHostSet[host]; ok {
		return true
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	candidate := host
	for {
		dot := strings.IndexByte(candidate, '.')
		if dot < 0 {
			break
		}
		candidate = candidate[dot+1:]
		if !strings.Contains(candidate, ".") {
			break
		}
		if _, ok := p.allowedHostSet[candidate]; ok {
			return true
		}
	}
	return false
}

// WriteDemoSandboxRestricted 向调用方输出标准 403 DEMO_SANDBOX_RESTRICTED 错误响应。
func WriteDemoSandboxRestricted(logger *slog.Logger, w http.ResponseWriter, r *http.Request, message string) {
	if strings.TrimSpace(message) == "" {
		message = "action is restricted in demo sandbox"
	}
	httpx.WriteError(logger, r.Context(), w, http.StatusForbidden, CodeDemoSandboxRestricted, message)
}
