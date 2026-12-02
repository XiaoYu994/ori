package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"ori/internal/demo"
	"ori/internal/platform/job"
)

const demoRedisDeleteTimeout = 2 * time.Second

// invalidateDemoCodesInRedis 删除被重置的演示短链缓存键，使旧状态立即可重新生效而不写入负缓存。
func invalidateDemoCodesInRedis(ctx context.Context, rdb *redis.Client, codes []string) {
	if rdb == nil || len(codes) == 0 {
		return
	}
	keys := make([]string, len(codes))
	for i, code := range codes {
		keys[i] = "ori:link:" + code
	}
	delCtx, cancel := context.WithTimeout(ctx, demoRedisDeleteTimeout)
	defer cancel()
	_ = rdb.Del(delCtx, keys...).Err()
}

/*
demoWorkerModule 在显式配置 DEMO_RESET_INTERVAL（worker.demo.reset_interval）时，
周期执行 demo.Seed(Reset: true) 并清理对应短码缓存，防止公网演示站数据长期被破坏。
*/
type demoWorkerModule struct {
	db               *sql.DB
	rdb              *redis.Client
	resetInterval    time.Duration
	webhookSecretKey string
	seed             func(context.Context, *sql.DB, demo.SeedOptions) (demo.SeedResult, error)
	invalidateCodes  func(context.Context, []string)
	logger           *slog.Logger
}

func (m demoWorkerModule) Name() string { return "demo" }

func (m demoWorkerModule) RegisterWorker(r WorkerRegistrar) error {
	if m.resetInterval <= 0 {
		return nil
	}
	seedFn := m.seed
	if seedFn == nil {
		if m.db == nil {
			return errors.New("demo worker db is nil")
		}
		seedFn = demo.Seed
	}
	invalidate := m.invalidateCodes
	if invalidate == nil {
		invalidate = func(ctx context.Context, codes []string) {
			invalidateDemoCodesInRedis(ctx, m.rdb, codes)
		}
	}

	r.Periodic(job.PeriodicTask{
		Name:     "demo.reset",
		Interval: m.resetInterval,
		Run: func(ctx context.Context) (int64, error) {
			res, err := seedFn(ctx, m.db, demo.SeedOptions{
				Reset:            true,
				WebhookSecretKey: m.webhookSecretKey,
			})
			if err != nil {
				return 0, err
			}
			invalidate(ctx, res.DeletedCodes)
			if m.logger != nil {
				m.logger.InfoContext(ctx, "demo periodic reset completed",
					"links", res.LinksSeeded,
					"deleted_codes", len(res.DeletedCodes),
					"reset_interval", m.resetInterval,
				)
			}
			return int64(res.LinksSeeded), nil
		},
	})
	return nil
}
