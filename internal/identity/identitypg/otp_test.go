package identitypg

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ori/internal/identity"
)

func mustOTPParams(t *testing.T, channel identity.OTPChannel, target, code string, ttl, cooldown time.Duration, maxPerHour, maxAttempts int) identity.OTPChallengeParams {
	t.Helper()
	norm, err := identity.NormalizeOTPTarget(channel, target)
	if err != nil {
		t.Fatalf("NormalizeOTPTarget(%q, %q): %v", channel, target, err)
	}
	salt := identity.NewOTPSalt()
	return identity.OTPChallengeParams{
		Channel:     channel,
		Target:      norm,
		CodeSalt:    salt,
		CodeHash:    identity.HashOTPCode(salt, channel, norm, code),
		TTL:         ttl,
		Cooldown:    cooldown,
		MaxPerHour:  maxPerHour,
		MaxAttempts: maxAttempts,
	}
}

func TestOTPChallengeLifecycleCooldownAndRateLimit(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name    string
		channel identity.OTPChannel
		target  string
	}{
		{name: "phone", channel: identity.OTPChannelPhone, target: "+8613800138001"},
		{name: "email", channel: identity.OTPChannelEmail, target: "otp-user@example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 1. 首次创建成功；立即重发命中冷却期返回 ErrOTPCooldown。
			id1, err := store.CreateOTPChallenge(ctx, mustOTPParams(t, tc.channel, tc.target, "111111", 5*time.Minute, time.Minute, 5, 5))
			if err != nil || id1 <= 0 {
				t.Fatalf("first CreateOTPChallenge = (%d, %v)", id1, err)
			}
			_, err = store.CreateOTPChallenge(ctx, mustOTPParams(t, tc.channel, tc.target, "222222", 5*time.Minute, time.Minute, 5, 5))
			if !errors.Is(err, identity.ErrOTPCooldown) {
				t.Fatalf("second immediate create err = %v, want ErrOTPCooldown", err)
			}
			if retryAfter, ok := identity.OTPRetryAfter(err); !ok || retryAfter <= 0 {
				t.Fatalf("cooldown RetryAfter = (%v, %v), want positive", retryAfter, ok)
			}

			// 2. 删除未送达挑战（preserveQuota=false）后，冷却与小时额度一并回滚，立即重发成功。
			if err := store.RollbackUnsentOTPChallenge(ctx, id1, false); err != nil {
				t.Fatalf("RollbackUnsentOTPChallenge(preserveQuota=false): %v", err)
			}
			id2, err := store.CreateOTPChallenge(ctx, mustOTPParams(t, tc.channel, tc.target, "222222", 5*time.Minute, time.Minute, 2, 5))
			if err != nil || id2 <= 0 {
				t.Fatalf("create after rollback = (%d, %v)", id2, err)
			}

			// 2b. 断连/超时保留额度回滚（preserveQuota=true）：立即作废验证码（不能核验），但保留冷却拦截。
			idPreserved, err := store.CreateOTPChallenge(ctx, mustOTPParams(t, tc.channel, tc.target, "222222", 5*time.Minute, 0, 5, 5))
			if err != nil || idPreserved <= 0 {
				t.Fatalf("create before preserved rollback = (%d, %v)", idPreserved, err)
			}
			if err := store.RollbackUnsentOTPChallenge(ctx, idPreserved, true); err != nil {
				t.Fatalf("RollbackUnsentOTPChallenge(preserveQuota=true): %v", err)
			}
			if err := store.VerifyOTPChallenge(ctx, tc.channel, tc.target, "222222"); !errors.Is(err, identity.ErrOTPInvalid) {
				t.Fatalf("verify invalidated preserved challenge err = %v, want ErrOTPInvalid", err)
			}
			if _, err := store.CreateOTPChallenge(ctx, mustOTPParams(t, tc.channel, tc.target, "222222", 5*time.Minute, time.Minute, 5, 5)); !errors.Is(err, identity.ErrOTPCooldown) {
				t.Fatalf("create during cooldown after preserveQuota rollback err = %v, want ErrOTPCooldown", err)
			}

			// 3. 跳过冷却重发新码时，旧码自动作废，只有新码有效；达到每小时上限 3 次（含保留额度的 idPreserved）后触发 ErrOTPRateLimited。
			id3, err := store.CreateOTPChallenge(ctx, mustOTPParams(t, tc.channel, tc.target, "333333", 5*time.Minute, 0, 3, 5))
			if err != nil || id3 <= 0 {
				t.Fatalf("second create within hourly cap = (%d, %v)", id3, err)
			}
			_, err = store.CreateOTPChallenge(ctx, mustOTPParams(t, tc.channel, tc.target, "444444", 5*time.Minute, 0, 3, 5))
			if !errors.Is(err, identity.ErrOTPRateLimited) {
				t.Fatalf("third create over hourly cap err = %v, want ErrOTPRateLimited", err)
			}

			// 旧码 222222 已作废，新码 333333 可核验一次，随后重放必须失败。
			if err := store.VerifyOTPChallenge(ctx, tc.channel, tc.target, "222222"); !errors.Is(err, identity.ErrOTPInvalid) {
				t.Fatalf("verify superseded code = %v, want ErrOTPInvalid", err)
			}
			if err := store.VerifyOTPChallenge(ctx, tc.channel, tc.target, "333333"); err != nil {
				t.Fatalf("verify active code = %v, want nil", err)
			}
			if err := store.VerifyOTPChallenge(ctx, tc.channel, tc.target, "333333"); !errors.Is(err, identity.ErrOTPInvalid) {
				t.Fatalf("replay consumed code = %v, want ErrOTPInvalid", err)
			}
		})
	}
}

func TestOTPChallengeMaxAttemptsAndConcurrentReplay(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()

	// 1. 错试达到 max_attempts=3 后自动作废，即使随后输入正确验证码也被拒绝。
	emailLock := "lock-test@example.com"
	if _, err := store.CreateOTPChallenge(ctx, mustOTPParams(t, identity.OTPChannelEmail, emailLock, "654321", 5*time.Minute, 0, 10, 3)); err != nil {
		t.Fatalf("CreateOTPChallenge: %v", err)
	}
	for i := range 3 {
		if err := store.VerifyOTPChallenge(ctx, identity.OTPChannelEmail, emailLock, "000000"); !errors.Is(err, identity.ErrOTPInvalid) {
			t.Fatalf("wrong attempt %d = %v, want ErrOTPInvalid", i+1, err)
		}
	}
	if err := store.VerifyOTPChallenge(ctx, identity.OTPChannelEmail, emailLock, "654321"); !errors.Is(err, identity.ErrOTPInvalid) {
		t.Fatalf("verify right code after lockout = %v, want ErrOTPInvalid", err)
	}

	// 2. 并发重放同一正确验证码：仅允许 1 个协程消费成功，其余全部 ErrOTPInvalid。
	phoneRace := "+8613800138003"
	if _, err := store.CreateOTPChallenge(ctx, mustOTPParams(t, identity.OTPChannelPhone, phoneRace, "987654", 5*time.Minute, 0, 10, 5)); err != nil {
		t.Fatalf("CreateOTPChallenge(race): %v", err)
	}
	const workers = 8
	start := make(chan struct{})
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		invalid   atomic.Int32
	)
	for range workers {
		wg.Go(func() {
			<-start
			err := store.VerifyOTPChallenge(ctx, identity.OTPChannelPhone, phoneRace, "987654")
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, identity.ErrOTPInvalid):
				invalid.Add(1)
			default:
				t.Errorf("unexpected concurrent verify error: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if succeeded.Load() != 1 || invalid.Load() != workers-1 {
		t.Fatalf("concurrent replay results: succeeded=%d invalid=%d, want 1/%d", succeeded.Load(), invalid.Load(), workers-1)
	}
}

func TestOTPChallengeExpiryAndCleanupBothChannels(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	phone := "+8613800138004"
	email := "cleanup@example.com"

	phoneID, err := store.CreateOTPChallenge(ctx, mustOTPParams(t, identity.OTPChannelPhone, phone, "123456", 5*time.Minute, 0, 10, 5))
	if err != nil {
		t.Fatalf("CreateOTPChallenge(phone): %v", err)
	}
	emailID, err := store.CreateOTPChallenge(ctx, mustOTPParams(t, identity.OTPChannelEmail, email, "654321", 5*time.Minute, 0, 10, 5))
	if err != nil {
		t.Fatalf("CreateOTPChallenge(email): %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`UPDATE otp_challenges SET created_at = now() - interval '48 hours', expires_at = now() - interval '47 hours' WHERE id IN ($1, $2)`,
		phoneID, emailID,
	); err != nil {
		t.Fatalf("backdate otp challenges: %v", err)
	}

	if err := store.VerifyOTPChallenge(ctx, identity.OTPChannelPhone, phone, "123456"); !errors.Is(err, identity.ErrOTPInvalid) {
		t.Fatalf("verify expired phone code = %v, want ErrOTPInvalid", err)
	}
	if err := store.VerifyOTPChallenge(ctx, identity.OTPChannelEmail, email, "654321"); !errors.Is(err, identity.ErrOTPInvalid) {
		t.Fatalf("verify expired email code = %v, want ErrOTPInvalid", err)
	}

	deleted, err := store.CleanupExpiredOTPChallenges(ctx, 24*time.Hour, 100)
	if err != nil || deleted != 2 {
		t.Fatalf("CleanupExpiredOTPChallenges = (%d, %v), want (2, nil)", deleted, err)
	}

	// 新建一条刚创建未过期的记录，不应被清理。
	if _, err := store.CreateOTPChallenge(ctx, mustOTPParams(t, identity.OTPChannelEmail, email, "234567", 5*time.Minute, 0, 10, 5)); err != nil {
		t.Fatalf("create fresh challenge: %v", err)
	}
	deleted, err = store.CleanupExpiredOTPChallenges(ctx, 24*time.Hour, 100)
	if err != nil || deleted != 0 {
		t.Fatalf("cleanup fresh challenge = (%d, %v), want (0, nil)", deleted, err)
	}
}

func TestPhoneIdentitySessionSkipsEmailInvitations(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	// 手机号登录产出空邮箱且 EmailVerified=false，可正常建档签发会话且可重复登录复用同一用户。
	id := identity.ExternalIdentity{
		Issuer:        identity.PhoneIssuer,
		Subject:       "+8613800138005",
		Email:         "",
		EmailVerified: false,
		Name:          identity.MaskPhone("+8613800138005"),
	}
	first, err := store.CreateSessionForIdentity(ctx, id, time.Hour)
	if err != nil {
		t.Fatalf("first phone session: %v", err)
	}
	if first.User.Email != "" || first.User.Name != "+86****8005" {
		t.Fatalf("first phone user = %+v", first.User)
	}
	second, err := store.CreateSessionForIdentity(ctx, id, time.Hour)
	if err != nil {
		t.Fatalf("second phone session: %v", err)
	}
	if second.User.ID != first.User.ID {
		t.Fatalf("repeat phone login created new user: %d vs %d", second.User.ID, first.User.ID)
	}
}

func TestOTPExplainPlansPreserveIndexes(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `TRUNCATE otp_challenges RESTART IDENTITY`)
	})

	if _, err := store.db.ExecContext(ctx, `
INSERT INTO otp_challenges (channel, target, code_salt, code_hash, created_at, expires_at, consumed_at)
SELECT CASE WHEN g % 2 = 0 THEN 'email' ELSE 'phone' END,
       CASE WHEN g % 2 = 0 THEN 'otp' || g || '@example.com' ELSE '+86138' || lpad(g::text, 8, '0') END,
       decode(repeat('ab', 16), 'hex'),
       decode(repeat('cd', 32), 'hex'),
       now() - interval '2 hours',
       CASE WHEN g % 10 = 0 THEN now() + interval '5 minutes' ELSE now() - interval '1 hour' END,
       CASE WHEN g % 10 = 0 THEN NULL ELSE now() - interval '90 minutes' END
FROM generate_series(1, 5000) AS g`); err != nil {
		t.Fatalf("seed otp_challenges: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `ANALYZE otp_challenges`); err != nil {
		t.Fatalf("analyze otp_challenges: %v", err)
	}

	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	windowPlan := explainTxQuery(t, ctx, tx, otpWindowStatsSQL,
		"email", "otp4200@example.com", otpRateWindow.Microseconds(), otpRateWindow.Microseconds(),
	)
	if !strings.Contains(windowPlan, "idx_otp_channel_target_created_at") || strings.Contains(windowPlan, "Seq Scan on otp_challenges") {
		t.Errorf("otpWindowStatsSQL missed idx_otp_channel_target_created_at:\n%s", windowPlan)
	}

	lockSelect := strings.TrimSuffix(lockActiveOTPChallengeSQL, "\nFOR UPDATE")
	activePlan := explainTxQuery(t, ctx, tx, lockSelect, "email", "otp4200@example.com")
	if !strings.Contains(activePlan, "uq_otp_active_channel_target") || strings.Contains(activePlan, "Seq Scan on otp_challenges") {
		t.Errorf("lockActiveOTPChallengeSQL missed uq_otp_active_channel_target:\n%s", activePlan)
	}

	cleanupSelect := `SELECT id FROM otp_challenges WHERE expires_at < now() - ($1::bigint * interval '1 microsecond') ORDER BY expires_at LIMIT $2`
	cleanupPlan := explainTxQuery(t, ctx, tx, cleanupSelect, (30 * time.Minute).Microseconds(), 100)
	if !strings.Contains(cleanupPlan, "idx_otp_expires_at") || strings.Contains(cleanupPlan, "Seq Scan on otp_challenges") {
		t.Errorf("cleanupExpiredOTPChallengesSQL missed idx_otp_expires_at:\n%s", cleanupPlan)
	}
}
