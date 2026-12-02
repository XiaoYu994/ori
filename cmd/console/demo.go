package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"ori/internal/demo"
	"ori/internal/platform/pgdb"
	"ori/internal/platform/redisdb"
)

type demoSeedOptions struct {
	reset bool
}

func parseDemoCommand(args []string, stderr io.Writer) (demoSeedOptions, bool, error) {
	if len(args) == 0 {
		writeUsage(stderr)
		return demoSeedOptions{}, false, errUsage
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		writeUsage(stderr)
		return demoSeedOptions{}, false, nil
	}
	if args[0] != "seed" {
		writeUsage(stderr)
		return demoSeedOptions{}, false, errUsage
	}

	fs := newFlagSet("demo seed", stderr)
	resetFlag := fs.Bool("reset", false, "清理既有演示组织与演示账号数据后重新初始化")
	ok, err := parseFlags(fs, args[1:], stderr)
	if !ok {
		return demoSeedOptions{}, false, err
	}
	return demoSeedOptions{reset: *resetFlag}, true, nil
}

func runDemoSeed(opts demoSeedOptions, stdout io.Writer) error {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dsn == "" {
		return errors.New("DATABASE_URL is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := pgdb.Open(ctx, dsn, pgdb.DefaultPoolConfig())
	if err != nil {
		return fmt.Errorf("connect postgres: %w", err)
	}
	defer func() { _ = db.Close() }()

	res, err := demo.Seed(ctx, db, demo.SeedOptions{
		Reset:            opts.reset,
		WebhookSecretKey: strings.TrimSpace(os.Getenv("WEBHOOK_SECRET_KEY")),
	})
	if err != nil {
		return err
	}

	if opts.reset && len(res.DeletedCodes) > 0 {
		invalidateDemoRedisBestEffort(ctx, res.DeletedCodes)
	}

	return printDemoSeedResult(stdout, res)
}

func invalidateDemoRedisBestEffort(ctx context.Context, codes []string) {
	redisURL := strings.TrimSpace(os.Getenv("REDIS_URL"))
	if redisURL == "" || len(codes) == 0 {
		return
	}
	rdb, err := redisdb.NewClient(redisURL)
	if err != nil {
		return
	}
	defer func() { _ = rdb.Close() }()

	keys := make([]string, len(codes))
	for i, code := range codes {
		keys[i] = "ori:link:" + code
	}
	delCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = rdb.Del(delCtx, keys...).Err()
}

func printDemoSeedResult(w io.Writer, res demo.SeedResult) error {
	if res.AlreadySeeded {
		if _, err := fmt.Fprintln(w, "demo seed: already initialized (use --reset to rebuild)"); err != nil {
			return err
		}
	} else {
		action := "seeded"
		if res.ResetPerformed {
			action = "reset and seeded"
		}
		if _, err := fmt.Fprintf(w, "demo seed: %s (%d links, %d days, %d clicks, %d uv, %d audit_logs, %d api_keys, %d webhooks)\n",
			action, res.LinksSeeded, res.DaysSeeded, res.TotalClicks, res.TotalUV,
			res.AuditLogsSeeded, res.APIKeysSeeded, res.WebhooksSeeded); err != nil {
			return err
		}
	}
	for _, org := range res.Orgs {
		if _, err := fmt.Fprintf(w, "  org[%d]: %s (%s) links=%d usage=%d/%d\n",
			org.ID, org.Name, org.ExternalID, org.LinkCount, org.LinkUsage, org.LinkQuota); err != nil {
			return err
		}
	}
	for _, p := range demo.LoginPersonas() {
		if _, err := fmt.Fprintf(w, "  persona[%s]: %s <%s>\n", p.Role, p.Name, p.Email); err != nil {
			return err
		}
	}
	return nil
}
