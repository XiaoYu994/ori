package invitejob

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"ori/internal/identity"
	"ori/internal/platform/mailer"
)

// BuildInvitationMessage 构造成员邀请通知纯文本邮件，根据 consolePublicURL 与 inviteToken 生成直兑链接或降级提示。
func BuildInvitationMessage(target identity.InvitationEmailTarget, consolePublicURL, inviteToken string) mailer.Message {
	orgName := strings.TrimSpace(target.TenantName)
	if orgName == "" {
		orgName = fmt.Sprintf("组织 #%d", target.TenantID)
	}

	inviter := strings.TrimSpace(target.InviterName)
	switch {
	case inviter != "" && strings.TrimSpace(target.InviterEmail) != "":
		inviter = fmt.Sprintf("%s (%s)", inviter, strings.TrimSpace(target.InviterEmail))
	case inviter == "" && strings.TrimSpace(target.InviterEmail) != "":
		inviter = strings.TrimSpace(target.InviterEmail)
	case inviter == "":
		inviter = "组织管理员"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "你好，\n\n")
	fmt.Fprintf(&b, "%s 邀请你加入 Ori 组织「%s」，分配角色为 %s。\n\n", inviter, orgName, target.Role)
	fmt.Fprintf(&b, "受邀邮箱：%s\n", target.Email)
	if target.ExpiresAt != nil {
		fmt.Fprintf(&b, "邀请有效期至：%s\n", target.ExpiresAt.UTC().Format(time.RFC3339))
	} else {
		fmt.Fprintf(&b, "邀请有效期：长期有效（兑现前可随时撤销）\n")
	}

	baseURL := strings.TrimRight(strings.TrimSpace(consolePublicURL), "/")
	token := strings.TrimSpace(inviteToken)
	switch {
	case baseURL != "" && token != "":
		fmt.Fprintf(&b, "\n请打开以下专属邀请链接确认加入组织（支持先登录或已登录账号直接确认）：\n%s/invitations/accept?token=%s\n", baseURL, url.QueryEscape(token))
	case baseURL != "":
		fmt.Fprintf(&b, "\n请使用邮箱 %s 登录控制台即可自动加入组织：\n%s/login\n", target.Email, baseURL)
	default:
		fmt.Fprintf(&b, "\n请向管理员获取 Ori 控制台地址，并使用邮箱 %s 登录，系统将自动兑现该邀请。\n", target.Email)
	}

	return mailer.Message{
		To:      target.Email,
		Subject: fmt.Sprintf("Ori 邀请：加入组织「%s」", orgName),
		Body:    b.String(),
	}
}
