package invitejob

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

	"ori/internal/identity"
	"ori/internal/platform/job"
	"ori/internal/platform/logx"
	"ori/internal/platform/mailer"
)

// EmailTargetStore 定义 invitation.email 任务处理器依赖的最小只读查询接口。
type EmailTargetStore interface {
	GetInvitationEmailTarget(ctx context.Context, invitationID int64) (mailer.InvitationEmailTarget, error)
}

type invitationEmailPayload struct {
	InvitationID int64  `json:"invitation_id"`
	Token        string `json:"token,omitempty"`
}

/*
NewHandler 返回消费 invitation.email 任务的 job.Handler：
1. 未配置 SMTP（sender == nil）时返回 job.Skip("smtp not configured")，不阻断无邮件环境；
2. 回表读取邀请最新状态、组织名与邀请人信息；已不存在、已兑现、已撤销、被替代或已过期一律 job.Skip；
3. 构造纯文本邀请邮件通过 SMTP 发送；5xx/配置错误转成 job.Permanent，4xx/网络超时按退避重试。
*/
func NewHandler(store EmailTargetStore, sender mailer.Sender, consolePublicURL string, logger *slog.Logger) job.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	inner := job.JSONHandler(func(ctx context.Context, _ job.Job, p invitationEmailPayload) error {
		if p.InvitationID <= 0 {
			return job.Permanent(errors.New("invitation.email payload missing invitation_id"))
		}
		logx.AddJobAttrs(ctx, slog.Int64("invitation_id", p.InvitationID))

		target, err := store.GetInvitationEmailTarget(ctx, p.InvitationID)
		if err != nil {
			if errors.Is(err, identity.ErrInvitationNotFound) {
				return job.Skip("invitation deleted before email send")
			}
			return err
		}
		emailDomain := emailDomainForLog(target.Email)
		if emailDomain != "" {
			logx.AddJobAttrs(ctx, slog.String("email_domain", emailDomain))
		}
		if !target.Pending(time.Now().UTC()) {
			return job.Skip("invitation is no longer pending")
		}

		msg := mailer.BuildInvitationMessage(target, consolePublicURL, p.Token)
		if err := sender.Send(ctx, msg); err != nil {
			if mailer.IsPermanent(err) {
				return job.Permanent(err)
			}
			return err
		}
		logger.InfoContext(ctx, "sent invitation email",
			"invitation_id", target.InvitationID,
			"email_domain", emailDomain,
		)
		return nil
	})
	return func(ctx context.Context, j job.Job) error {
		if sender == nil {
			return job.Skip("smtp not configured")
		}
		return inner(ctx, j)
	}
}

func emailDomainForLog(email string) string {
	_, domain, ok := strings.Cut(email, "@")
	if !ok {
		return ""
	}
	return domain
}
