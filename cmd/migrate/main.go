/*
Command migrate 把 PostgreSQL 迁到最新结构。

相当于 Java 里的 Flyway：每个版本一对 up/down SQL，执行记录在 schema_migrations。
不在 HTTP 进程启动时跑。redirector 和 console 以后会同时启动，改表是部署步骤。
表结构只由这个命令改：compose 不把 migrations/ 挂进数据库的初始化目录。

没有选 goose：goose 把 up 和 down 写在同一个文件里，整份 SQL 交给 psql 时
会把回滚也执行掉。这里 up 和 down 分文件，并通过 go:embed 编入二进制。

连接用 golang-migrate 的 postgres 驱动（lib/pq），这样连接串保持
postgres://，不用改成 pgx5://。业务进程仍然用 pgx。
*/
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	pgmigrate "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"

	"ori/internal/platform/buildinfo"
	"ori/migrations"
)

const (
	defaultLockTimeout      = 3 * time.Second
	defaultStatementTimeout = 30 * time.Second
	defaultConnectTimeout   = 10 * time.Second
)

// errUsage 表示参数不对。main 用它选择退出码 2，并且不再重复打印错误。
var errUsage = errors.New("usage")

const usageText = `用法:
  migrate up [-database URL] [-lock-timeout 3s] [-statement-timeout 30s]
  migrate down [-database URL] [-lock-timeout 3s] [-statement-timeout 30s]
  migrate steps -n N [-database URL] [-lock-timeout 3s] [-statement-timeout 30s]
  migrate force -v VERSION -yes [-database URL]
  migrate version [-database URL]
  migrate --version

只允许库名 ori 或以 ori_ 开头的库：
ori 是默认库，ori_test 是测试库，部署可用 ori_ 前缀区分环境。
up 把库迁到最新。down 与负数 steps 只允许库名以 _test 结尾。
force 仅在确认现场状态后用于修复 schema_migrations dirty，必须显式传 -yes。
连接串按 -database > MIGRATE_DATABASE_URL > DATABASE_URL 解析（支持 DDL/DML 双账号隔离）。
--version 输出当前二进制的构建版本信息，不连接数据库。
`

type operation int

const (
	opUp operation = iota
	opDown
	opVersion
	opSteps
	opForce
)

type migrateOptions struct {
	op               operation
	dsn              string
	steps            int
	forceVersion     int
	lockTimeout      time.Duration
	statementTimeout time.Duration
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr, applyMigrations); err != nil {
		if !errors.Is(err, errUsage) {
			_, _ = fmt.Fprintf(os.Stderr, "migrate: %v\n", err)
		}
		if errors.Is(err, errUsage) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func writeUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, usageText)
}

func run(args []string, stdout, stderr io.Writer, apply func(migrateOptions) (string, error)) error {
	if len(args) == 0 {
		writeUsage(stderr)
		return errUsage
	}
	if args[0] == "--version" || args[0] == "-version" {
		if len(args) != 1 {
			writeUsage(stderr)
			return errUsage
		}
		_, err := fmt.Fprintf(stdout, "migrate %s\n", buildinfo.Current())
		return err
	}
	op, ok := parseOperation(args[0])
	if !ok {
		writeUsage(stderr)
		return errUsage
	}

	opts, err := parseOptions(op, args[1:], stderr)
	if err != nil {
		return err
	}

	dsn, err := resolveDSN(opts.dsn)
	if err != nil {
		return err
	}
	opts.dsn = dsn

	name, err := databaseName(opts.dsn)
	if err != nil {
		return err
	}
	if err := allow(opts, name); err != nil {
		return err
	}

	version, err := apply(opts)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "schema version: %s\n", version)
	return err
}

func parseOperation(name string) (operation, bool) {
	switch name {
	case "up":
		return opUp, true
	case "down":
		return opDown, true
	case "version":
		return opVersion, true
	case "steps":
		return opSteps, true
	case "force":
		return opForce, true
	default:
		return 0, false
	}
}

func parseOptions(op operation, args []string, stderr io.Writer) (migrateOptions, error) {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { writeUsage(stderr) }

	dsnFlag := fs.String("database", "", "覆盖 MIGRATE_DATABASE_URL / DATABASE_URL")
	var (
		lockTimeout      = defaultLockTimeout
		statementTimeout = defaultStatementTimeout
		stepsN           *int
		forceVersion     *int
		forceYes         *bool
	)
	if op == opUp || op == opDown || op == opSteps {
		fs.DurationVar(&lockTimeout, "lock-timeout", defaultLockTimeout, "DDL 锁等待上限（0 表示不限制）")
		fs.DurationVar(&statementTimeout, "statement-timeout", defaultStatementTimeout, "单条迁移语句超时上限（0 表示不限制）")
	}
	if op == opSteps {
		stepsN = fs.Int("n", 0, "迁移步数（正数向前，负数回滚且仅限 *_test 库）")
	}
	if op == opForce {
		forceVersion = fs.Int("v", -2, "强制写入的目标版本号（-1 表示清空为 none）")
		forceYes = fs.Bool("yes", false, "确认已核实数据库状态并允许直接修改 schema_migrations")
	}

	if err := fs.Parse(args); err != nil {
		return migrateOptions{}, errUsage
	}
	if fs.NArg() != 0 {
		writeUsage(stderr)
		return migrateOptions{}, errUsage
	}
	if lockTimeout < 0 {
		return migrateOptions{}, errors.New("lock-timeout must not be negative")
	}
	if statementTimeout < 0 {
		return migrateOptions{}, errors.New("statement-timeout must not be negative")
	}

	opts := migrateOptions{
		op:               op,
		dsn:              *dsnFlag,
		lockTimeout:      lockTimeout,
		statementTimeout: statementTimeout,
	}
	if op == opSteps {
		if *stepsN == 0 {
			writeUsage(stderr)
			return migrateOptions{}, errUsage
		}
		opts.steps = *stepsN
	}
	if op == opForce {
		visited := make(map[string]bool)
		fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
		if !visited["v"] || *forceVersion < -1 {
			writeUsage(stderr)
			return migrateOptions{}, errUsage
		}
		if !*forceYes {
			return migrateOptions{}, errors.New("force modifies schema_migrations without executing SQL; pass -yes after verifying database state")
		}
		opts.forceVersion = *forceVersion
	}
	return opts, nil
}

func resolveDSN(flagDSN string) (string, error) {
	for _, candidate := range []string{flagDSN, os.Getenv("MIGRATE_DATABASE_URL"), os.Getenv("DATABASE_URL")} {
		if s := strings.TrimSpace(candidate); s != "" {
			return s, nil
		}
	}
	return "", errors.New("MIGRATE_DATABASE_URL or DATABASE_URL is required")
}

/*
databaseName 取出真正会连上的库名。
lib/pq 同时接受路径和查询参数里的 dbname，只看路径时，
查询参数可以把连接指到另一个库。解析失败时不回显原始字符串，避免密码被打出来。
*/
func databaseName(dsn string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return "", errors.New("database url is invalid")
	}
	pathName := strings.TrimPrefix(u.Path, "/")
	if strings.Contains(pathName, "/") {
		return "", errors.New("database url has no database name")
	}

	queryName := ""
	seenQuery := false
	for _, n := range u.Query()["dbname"] {
		if n == "" {
			continue
		}
		if seenQuery && n != queryName {
			return "", errors.New("database url has conflicting dbname")
		}
		queryName = n
		seenQuery = true
	}
	if seenQuery && pathName != "" && queryName != pathName {
		return "", errors.New("database url has conflicting dbname")
	}
	name := pathName
	if seenQuery {
		name = queryName
	}
	if name == "" {
		return "", errors.New("database url has no database name")
	}
	return name, nil
}

/*
allow 只放行本项目的库。
项目库叫 ori，测试库叫 ori_test，部署环境用 ori_ 前缀区分。
down 与负数 steps 会回滚删表，只留给名字以 _test 结尾的测试库。
*/
func allow(opts migrateOptions, name string) error {
	if name != "ori" && !strings.HasPrefix(name, "ori_") {
		return fmt.Errorf("refusing to migrate %q: not an ori database", name)
	}
	isRollback := opts.op == opDown || (opts.op == opSteps && opts.steps < 0)
	if isRollback && !strings.HasSuffix(name, "_test") {
		return fmt.Errorf("rollback only allows a database name ending in _test, got %q", name)
	}
	return nil
}

func openMigrationConn(ctx context.Context, dsn string, lockTimeout, statementTimeout time.Duration) (*sql.DB, *sql.Conn, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("acquire postgres conn: %w", err)
	}
	if err := conn.PingContext(ctx); err != nil {
		_ = conn.Close()
		_ = db.Close()
		return nil, nil, fmt.Errorf("ping postgres: %w", err)
	}
	if err := setSessionTimeout(ctx, conn, "lock_timeout", lockTimeout); err != nil {
		_ = conn.Close()
		_ = db.Close()
		return nil, nil, err
	}
	if err := setSessionTimeout(ctx, conn, "statement_timeout", statementTimeout); err != nil {
		_ = conn.Close()
		_ = db.Close()
		return nil, nil, err
	}
	return db, conn, nil
}

func setSessionTimeout(ctx context.Context, conn *sql.Conn, param string, d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("%s must not be negative", param)
	}
	var stmt string
	if d == 0 {
		stmt = fmt.Sprintf("SET %s = '0'", param)
	} else {
		// 避免小于 1ms 的正超时被截断成 '0ms'（PostgreSQL 将 0 视为不限时）。
		ms := max(d.Milliseconds(), 1)
		stmt = fmt.Sprintf("SET %s = '%dms'", param, ms)
	}
	if _, err := conn.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("set %s: %w", param, err)
	}
	return nil
}

func applyMigrations(opts migrateOptions) (string, error) {
	return applyMigrationsWithFS(opts, migrations.FS, "")
}

func applyMigrationsWithFS(opts migrateOptions, fsys fs.FS, migrationsTable string) (string, error) {
	src, err := iofs.New(fsys, ".")
	if err != nil {
		return "", fmt.Errorf("open embedded migrations: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultConnectTimeout)
	defer cancel()
	db, conn, err := openMigrationConn(ctx, opts.dsn, opts.lockTimeout, opts.statementTimeout)
	if err != nil {
		_ = src.Close()
		return "", err
	}

	/*
		故意不开启 MultiStatementEnabled：golang-migrate 的 multistmt.Parse 仅按分号机械切分，
		会拆坏历史迁移（013/016/022/027）里的 PL/pgSQL DO $$ ... $$ 与函数体。
		保持单文件单次简单查询后，只包含单条 CREATE INDEX CONCURRENTLY ... 的文件仍会在隐式事务外执行，
		同时自动继承上面在会话级注入的 lock_timeout 与 statement_timeout。
	*/
	driver, err := pgmigrate.WithConnection(ctx, conn, &pgmigrate.Config{
		MigrationsTable: migrationsTable,
	})
	if err != nil {
		srcErr := src.Close()
		connErr := conn.Close()
		poolErr := db.Close()
		return "", errors.Join(fmt.Errorf("open postgres driver: %w", err), srcErr, connErr, poolErr)
	}

	m, err := migrate.NewWithInstance("iofs", src, "postgres", driver)
	if err != nil {
		srcErr := src.Close()
		drvErr := driver.Close()
		poolErr := db.Close()
		return "", errors.Join(fmt.Errorf("open migrations: %w", err), srcErr, drvErr, poolErr)
	}

	var opErr error
	switch opts.op {
	case opUp:
		opErr = m.Up()
	case opDown:
		opErr = m.Down()
	case opSteps:
		opErr = m.Steps(opts.steps)
	case opForce:
		opErr = m.Force(opts.forceVersion)
	case opVersion:
	}
	if opErr != nil && !errors.Is(opErr, migrate.ErrNoChange) {
		srcErr, drvErr := m.Close()
		poolErr := db.Close()
		return "", errors.Join(opErr, srcErr, drvErr, poolErr)
	}

	version, dirty, verErr := m.Version()
	srcErr, drvErr := m.Close()
	poolErr := db.Close()
	if verErr != nil && !errors.Is(verErr, migrate.ErrNilVersion) {
		return "", errors.Join(verErr, srcErr, drvErr, poolErr)
	}
	if closeErr := errors.Join(srcErr, drvErr, poolErr); closeErr != nil {
		return "", closeErr
	}
	if errors.Is(verErr, migrate.ErrNilVersion) {
		return "none", nil
	}
	if dirty {
		return "", fmt.Errorf("schema version %d is dirty", version)
	}
	return fmt.Sprintf("%d", version), nil
}
