package domainjob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"ori/internal/link"
	"ori/internal/platform/events"
	"ori/internal/platform/job"
	"ori/internal/platform/logx"
)

const defaultDNSTimeout = 5 * time.Second

// TXTResolver 抽象 DNS TXT 记录查询能力，便于测试注入假解析器避免外网依赖。
type TXTResolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// DomainVerifyStore 定义 domain.verify 后台处理器需要的存储读写能力。
type DomainVerifyStore interface {
	GetDomainForVerify(ctx context.Context, domainID int64) (*link.Domain, error)
	UpdateDomainVerification(ctx context.Context, domainID int64, verified bool, errMsg string) (*link.Domain, error)
}

// DomainCacheInvalidator 在域名校验状态落库后失效跳转端的域名验证缓存（nil 时跳过）。
type DomainCacheInvalidator interface {
	InvalidateDomain(ctx context.Context, host string, activeCodes []string)
}

type domainVerifyAffectedCodesStore interface {
	UpdateDomainVerificationWithCodes(ctx context.Context, domainID int64, verified bool, errMsg string) (*link.Domain, []string, error)
}

type domainVerifyGuardedStore interface {
	UpdateDomainVerificationIfUnchanged(ctx context.Context, domainID int64, expectedUpdatedAt time.Time, verified bool, errMsg string) (*link.Domain, []string, bool, error)
}

type domainVerifiedCacheSetter interface {
	SetDomainVerified(ctx context.Context, host string, verified bool, activeCodes []string)
}

// Options 配置 domain.verify 后台任务处理器。
type Options struct {
	Store      DomainVerifyStore
	Resolver   TXTResolver
	Cache      DomainCacheInvalidator
	Events     events.Publisher
	DNSTimeout time.Duration
	Logger     *slog.Logger
}

/*
NewHandler 返回消费 domain.verify 任务的 job.Handler：
 1. 校验载荷 domain_id 并回表读取最新域名（已删除则返回 job.Skip，零 DNS 查询）；
 2. 带独立超时查询 _ori-verify.<host> TXT 记录，命中随机令牌即落库 verified、清域名缓存并推送 SSE；
 3. 未命中或暂态查询错误在非末次尝试返回普通 error 走队列指数退避重试，仅末次尝试仍失败才写 failed 与 last_error；
    worker 关闭导致父 ctx 取消时直接向上传递取消，绝不误标失败。
*/
func NewHandler(opts Options) job.Handler {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	resolver := opts.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dnsTimeout := opts.DNSTimeout
	if dnsTimeout <= 0 {
		dnsTimeout = defaultDNSTimeout
	}

	return job.JSONHandler(func(ctx context.Context, j job.Job, p VerifyPayload) error {
		if opts.Store == nil {
			return job.Permanent(errors.New("domain.verify store is nil"))
		}
		if p.DomainID <= 0 {
			return job.Permanent(errors.New("domain.verify payload missing domain_id"))
		}
		logx.AddJobAttrs(ctx, slog.Int64("domain_id", p.DomainID))

		dom, err := opts.Store.GetDomainForVerify(ctx, p.DomainID)
		if err != nil {
			if errors.Is(err, link.ErrDomainNotFound) {
				return job.Skip("domain deleted before verify")
			}
			return err
		}
		logx.AddJobAttrs(ctx, slog.String("domain_host", dom.Host))

		// 旧的退避重试任务若在更新的人工验证已通过之后才唤醒，直接跳过，避免重复查询 DNS。
		if !p.RequestedAt.IsZero() && dom.Status == link.DomainStatusVerified && dom.VerifiedAt != nil && dom.VerifiedAt.After(p.RequestedAt) {
			return job.Skip("domain already verified by a newer check")
		}

		txtHost := link.VerifyTXTRecordHost(dom.Host)
		dnsCtx, cancel := context.WithTimeout(ctx, dnsTimeout)
		records, lookupErr := resolver.LookupTXT(dnsCtx, txtHost)
		cancel()

		if lookupErr == nil && containsExactToken(records, dom.VerificationToken) {
			updated, updErr := opts.Store.UpdateDomainVerification(ctx, dom.ID, true, "")
			if updErr != nil {
				if errors.Is(updErr, link.ErrDomainNotFound) {
					return job.Skip("domain deleted during verify")
				}
				return updErr
			}
			// 若同一 host 已被其他组织抢先完成验证，落库已自动转为 failed；切勿清掉其他已验证组织的域名缓存。
			if updated.Status != link.DomainStatusVerified {
				publishDomainEvent(ctx, logger, opts.Events, updated, events.EventDomainVerifyFailed, "domain verification failed: "+updated.Host, map[string]any{
					"host":   updated.Host,
					"status": string(updated.Status),
					"error":  updated.LastError,
				})
				logger.WarnContext(ctx, "domain verification conflicted with another verified organization", "domain_id", updated.ID, "domain_host", updated.Host, "reason", updated.LastError)
				return nil
			}
			if opts.Cache != nil {
				if setter, ok := opts.Cache.(domainVerifiedCacheSetter); ok {
					setter.SetDomainVerified(ctx, updated.Host, true, nil)
				} else {
					opts.Cache.InvalidateDomain(ctx, updated.Host, nil)
				}
			}
			publishDomainEvent(ctx, logger, opts.Events, updated, events.EventDomainVerified, "domain verified: "+updated.Host, map[string]any{
				"host":   updated.Host,
				"status": string(updated.Status),
			})
			logger.InfoContext(ctx, "domain verified via dns txt", "domain_id", updated.ID, "domain_host", updated.Host)
			return nil
		}

		// 父任务 ctx 已取消（例如 worker 正在优雅关闭）：交还队列重投，绝不写入 failed 状态。
		if ctx.Err() != nil {
			return ctx.Err()
		}

		reason := formatVerifyFailureReason(txtHost, records, lookupErr)
		if j.Attempts < j.MaxAttempts {
			return errors.New(reason)
		}

		var (
			updated     *link.Domain
			activeCodes []string
			applied     = true
			updErr      error
		)
		if guardedStore, ok := opts.Store.(domainVerifyGuardedStore); ok {
			updated, activeCodes, applied, updErr = guardedStore.UpdateDomainVerificationIfUnchanged(ctx, dom.ID, dom.UpdatedAt, false, reason)
		} else if codeStore, ok := opts.Store.(domainVerifyAffectedCodesStore); ok {
			updated, activeCodes, updErr = codeStore.UpdateDomainVerificationWithCodes(ctx, dom.ID, false, reason)
		} else {
			updated, updErr = opts.Store.UpdateDomainVerification(ctx, dom.ID, false, reason)
		}
		if updErr != nil {
			if errors.Is(updErr, link.ErrDomainNotFound) {
				return job.Skip("domain deleted during verify")
			}
			return updErr
		}
		if !applied {
			return job.Skip("domain verification superseded by newer state")
		}
		if opts.Cache != nil {
			opts.Cache.InvalidateDomain(ctx, updated.Host, activeCodes)
		}
		publishDomainEvent(ctx, logger, opts.Events, updated, events.EventDomainVerifyFailed, "domain verification failed: "+updated.Host, map[string]any{
			"host":   updated.Host,
			"status": string(updated.Status),
			"error":  updated.LastError,
		})
		logger.WarnContext(ctx, "domain verification failed after max attempts", "domain_id", updated.ID, "domain_host", updated.Host, "reason", reason)
		return nil
	})
}

func containsExactToken(records []string, want string) bool {
	if want == "" {
		return false
	}
	for _, rec := range records {
		if strings.TrimSpace(rec) == want {
			return true
		}
	}
	return false
}

// formatVerifyFailureReason 生成写入 domains.last_error 与 SSE 的安全失败原因，
// 对 *net.DNSError / *net.OpError 等网络底层错误脱敏，避免泄露内网 DNS 解析器 IP:port 或集群拓扑。
func formatVerifyFailureReason(txtHost string, records []string, lookupErr error) string {
	if lookupErr != nil {
		if errors.Is(lookupErr, context.DeadlineExceeded) {
			return fmt.Sprintf("DNS TXT lookup timed out for %s", txtHost)
		}
		if dnsErr, ok := errors.AsType[*net.DNSError](lookupErr); ok {
			switch {
			case dnsErr.IsNotFound:
				return fmt.Sprintf("DNS TXT record not found for %s", txtHost)
			case dnsErr.IsTimeout || dnsErr.Timeout():
				return fmt.Sprintf("DNS TXT lookup timed out for %s", txtHost)
			default:
				return fmt.Sprintf("DNS TXT lookup failed for %s", txtHost)
			}
		}
		if opErr, ok := errors.AsType[*net.OpError](lookupErr); ok {
			if opErr.Timeout() {
				return fmt.Sprintf("DNS TXT lookup timed out for %s", txtHost)
			}
			return fmt.Sprintf("DNS TXT lookup failed for %s", txtHost)
		}
		if netErr, ok := errors.AsType[net.Error](lookupErr); ok && netErr.Timeout() {
			return fmt.Sprintf("DNS TXT lookup timed out for %s", txtHost)
		}
		return fmt.Sprintf("DNS TXT lookup failed for %s", txtHost)
	}
	if len(records) == 0 {
		return fmt.Sprintf("no DNS TXT record found on %s", txtHost)
	}
	return fmt.Sprintf("DNS TXT record on %s did not match verification token", txtHost)
}

func publishDomainEvent(ctx context.Context, logger *slog.Logger, pub events.Publisher, dom *link.Domain, evType events.EventType, summary string, data map[string]any) {
	if pub == nil || dom == nil {
		return
	}
	events.PublishBestEffort(ctx, pub, logger, events.Event{
		Type:         evType,
		TenantID:     dom.TenantID,
		ResourceType: events.ResourceDomain,
		ResourceID:   strconv.FormatInt(dom.ID, 10),
		Summary:      summary,
		Data:         data,
	})
}
