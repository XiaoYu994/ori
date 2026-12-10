package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"ori/migrations"
)

func TestRunUsage(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "no args"},
		{name: "unknown", args: []string{"sideways"}},
		{name: "extra", args: []string{"up", "now"}},
		{name: "version extra", args: []string{"--version", "extra"}},
		{name: "steps missing n", args: []string{"steps"}},
		{name: "steps zero", args: []string{"steps", "-n", "0"}},
		{name: "force missing v", args: []string{"force", "-yes"}},
		{name: "force v below -1", args: []string{"force", "-v", "-2", "-yes"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			called := false
			err := run(tt.args, &stdout, &stderr, func(migrateOptions) (string, error) {
				called = true
				return "", nil
			})
			if !errors.Is(err, errUsage) {
				t.Fatalf("error = %v, want usage", err)
			}
			if called {
				t.Fatal("apply was called")
			}
			if !strings.Contains(stderr.String(), "migrate up") {
				t.Fatalf("stderr = %q", stderr.String())
			}
		})
	}
}

func TestRunGuards(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		env        string
		migrateEnv string
		wantErr    string
	}{
		{
			name:    "missing url",
			args:    []string{"up"},
			wantErr: "DATABASE_URL is required",
		},
		{
			name:    "foreign database",
			args:    []string{"up", "-database", "postgres://localhost/other_db?sslmode=disable"},
			wantErr: "not an ori database",
		},
		{
			name:    "down on dev database",
			args:    []string{"down", "-database", "postgres://localhost/ori"},
			wantErr: "_test",
		},
		{
			name:    "negative steps on dev database",
			args:    []string{"steps", "-n", "-1", "-database", "postgres://localhost/ori"},
			wantErr: "_test",
		},
		{
			name:    "negative steps on prod database",
			args:    []string{"steps", "-n", "-2", "-database", "postgres://localhost/ori_prod"},
			wantErr: "_test",
		},
		{
			name:    "force without yes",
			args:    []string{"force", "-v", "27", "-database", "postgres://localhost/ori_prod"},
			wantErr: "-yes",
		},
		{
			name:    "negative lock timeout",
			args:    []string{"up", "-lock-timeout", "-1s", "-database", "postgres://localhost/ori"},
			wantErr: "lock-timeout must not be negative",
		},
		{
			name:    "negative statement timeout",
			args:    []string{"up", "-statement-timeout", "-1s", "-database", "postgres://localhost/ori"},
			wantErr: "statement-timeout must not be negative",
		},
		{
			name:    "env foreign database",
			args:    []string{"version"},
			env:     "postgres://localhost/other_db",
			wantErr: "not an ori database",
		},
		{
			name:       "migrate env foreign database",
			args:       []string{"version"},
			env:        "postgres://localhost/ori",
			migrateEnv: "postgres://localhost/other_db",
			wantErr:    "not an ori database",
		},
		{
			name:    "query dbname foreign database",
			args:    []string{"up", "-database", "postgres://localhost?dbname=other_db"},
			wantErr: "not an ori database",
		},
		{
			name:    "keyword dsn",
			args:    []string{"up", "-database", "host=localhost dbname=other_db password=s3cret"},
			wantErr: "invalid",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("MIGRATE_DATABASE_URL", tt.migrateEnv)
			t.Setenv("DATABASE_URL", tt.env)
			var stdout, stderr bytes.Buffer
			called := false
			err := run(tt.args, &stdout, &stderr, func(migrateOptions) (string, error) {
				called = true
				return "", nil
			})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "password=") {
				t.Fatalf("error leaked database url: %v", err)
			}
			if called {
				t.Fatal("apply was called")
			}
		})
	}
}

func TestAllow(t *testing.T) {
	tests := []struct {
		name    string
		opts    migrateOptions
		db      string
		wantErr string
	}{
		{name: "project database", opts: migrateOptions{op: opUp}, db: "ori"},
		{name: "test database", opts: migrateOptions{op: opUp}, db: "ori_test"},
		{name: "deployed database", opts: migrateOptions{op: opUp}, db: "ori_prod"},
		{name: "positive steps on prod", opts: migrateOptions{op: opSteps, steps: 1}, db: "ori_prod"},
		{name: "negative steps on test", opts: migrateOptions{op: opSteps, steps: -1}, db: "ori_test"},
		{name: "negative steps on prod", opts: migrateOptions{op: opSteps, steps: -1}, db: "ori_prod", wantErr: "_test"},
		{name: "force on prod", opts: migrateOptions{op: opForce, forceVersion: 27}, db: "ori_prod"},
		{name: "test database down", opts: migrateOptions{op: opDown}, db: "ori_test"},
		{name: "deployed database down", opts: migrateOptions{op: opDown}, db: "ori_prod", wantErr: "_test"},
		{name: "foreign database", opts: migrateOptions{op: opUp}, db: "other_db", wantErr: "not an ori database"},
		{name: "foreign database version", opts: migrateOptions{op: opVersion}, db: "other_db", wantErr: "not an ori database"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := allow(tt.opts, tt.db)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("allow: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestRunOptionsAndPrecedence(t *testing.T) {
	t.Run("up defaults and flag database precedence", func(t *testing.T) {
		t.Setenv("MIGRATE_DATABASE_URL", "postgres://localhost/ori_migrate")
		t.Setenv("DATABASE_URL", "postgres://localhost/ori_app")
		var stdout, stderr bytes.Buffer
		var got migrateOptions
		err := run([]string{"up", "-database", "postgres://localhost/ori_test"}, &stdout, &stderr,
			func(opts migrateOptions) (string, error) {
				got = opts
				return "27", nil
			})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if got.op != opUp || got.dsn != "postgres://localhost/ori_test" {
			t.Fatalf("opts = %+v", got)
		}
		if got.lockTimeout != defaultLockTimeout || got.statementTimeout != defaultStatementTimeout {
			t.Fatalf("timeouts = (%v, %v), want (%v, %v)", got.lockTimeout, got.statementTimeout, defaultLockTimeout, defaultStatementTimeout)
		}
		if stdout.String() != "schema version: 27\n" {
			t.Fatalf("stdout = %q", stdout.String())
		}
	})

	t.Run("MIGRATE_DATABASE_URL overrides DATABASE_URL", func(t *testing.T) {
		t.Setenv("MIGRATE_DATABASE_URL", "postgres://localhost/ori_migrate")
		t.Setenv("DATABASE_URL", "postgres://localhost/ori_app")
		var stdout, stderr bytes.Buffer
		var got migrateOptions
		err := run([]string{"up", "-lock-timeout", "0s", "-statement-timeout", "2m"}, &stdout, &stderr,
			func(opts migrateOptions) (string, error) {
				got = opts
				return "27", nil
			})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if got.dsn != "postgres://localhost/ori_migrate" || got.lockTimeout != 0 || got.statementTimeout != 2*time.Minute {
			t.Fatalf("opts = %+v", got)
		}
	})

	t.Run("steps positive and negative", func(t *testing.T) {
		t.Setenv("MIGRATE_DATABASE_URL", "")
		t.Setenv("DATABASE_URL", "postgres://localhost/ori_test")
		var stdout, stderr bytes.Buffer
		var got migrateOptions
		err := run([]string{"steps", "-n", "-2", "-lock-timeout", "500ms"}, &stdout, &stderr,
			func(opts migrateOptions) (string, error) {
				got = opts
				return "25", nil
			})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if got.op != opSteps || got.steps != -2 || got.lockTimeout != 500*time.Millisecond {
			t.Fatalf("opts = %+v", got)
		}
	})

	t.Run("force -v -1 and specific version", func(t *testing.T) {
		t.Setenv("MIGRATE_DATABASE_URL", "")
		t.Setenv("DATABASE_URL", "postgres://localhost/ori_prod")
		for _, v := range []int{-1, 0, 27} {
			var stdout, stderr bytes.Buffer
			var got migrateOptions
			err := run([]string{"force", "-v", strconv.Itoa(v), "-yes"}, &stdout, &stderr,
				func(opts migrateOptions) (string, error) {
					got = opts
					return "none", nil
				})
			if err != nil {
				t.Fatalf("force %d: %v", v, err)
			}
			if got.op != opForce || got.forceVersion != v {
				t.Fatalf("force %d opts = %+v", v, got)
			}
		}
	})
}

func TestRunBuildVersion(t *testing.T) {
	t.Setenv("MIGRATE_DATABASE_URL", "")
	t.Setenv("DATABASE_URL", "")
	for _, flagArg := range []string{"--version", "-version"} {
		t.Run(flagArg, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			called := false
			err := run([]string{flagArg}, &stdout, &stderr, func(migrateOptions) (string, error) {
				called = true
				return "", nil
			})
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if called {
				t.Fatal("apply was called")
			}
			if !strings.HasPrefix(stdout.String(), "migrate ") {
				t.Fatalf("stdout = %q, want prefix 'migrate '", stdout.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want empty", stderr.String())
			}
		})
	}
}

func TestDatabaseName(t *testing.T) {
	tests := []struct {
		dsn     string
		want    string
		wantErr bool
	}{
		{dsn: "postgres://user:pass@localhost:5432/ori_test?sslmode=disable", want: "ori_test"},
		{dsn: "postgresql://localhost/ori_test", want: "ori_test"},
		{dsn: "postgres://localhost/other_db", want: "other_db"},
		{dsn: "postgres://localhost?dbname=ori_test", want: "ori_test"},
		{dsn: "postgres://localhost/ori?dbname=other_db", wantErr: true},
		{dsn: "postgres://user:p%ss@localhost/ori", wantErr: true},
		{dsn: "host=localhost dbname=other_db password=s3cret", wantErr: true},
		{dsn: "postgres://localhost", wantErr: true},
		{dsn: "://bad", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.dsn, func(t *testing.T) {
			got, err := databaseName(tt.dsn)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				if strings.Contains(err.Error(), "p%ss") || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), tt.dsn) {
					t.Fatal("error leaked database url")
				}
				return
			}
			if err != nil {
				t.Fatalf("databaseName: %v", err)
			}
			if got != tt.want {
				t.Fatalf("name = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMigrationFilesPairedAndEmbedded(t *testing.T) {
	t.Chdir("../..")
	entries, diskSQLFiles, err := readMigrationFiles("migrations")
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}
	if len(entries) < 27 {
		t.Fatalf("versions = %d, want >= 27: %v", len(entries), entries)
	}
	for version := 1; version <= len(entries); version++ {
		pair, ok := entries[version]
		if !ok || !pair.up || !pair.down {
			t.Fatalf("version %d = %+v, want up and down", version, pair)
		}
	}

	embeddedEntries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatalf("read embedded migrations: %v", err)
	}
	var embeddedSQLFiles []string
	for _, e := range embeddedEntries {
		if e.IsDir() {
			t.Fatalf("unexpected embedded dir %s", e.Name())
		}
		embeddedSQLFiles = append(embeddedSQLFiles, e.Name())
	}
	slices.Sort(diskSQLFiles)
	slices.Sort(embeddedSQLFiles)
	if !slices.Equal(diskSQLFiles, embeddedSQLFiles) {
		t.Fatalf("embedded sql files mismatch:\n disk:     %v\n embedded: %v", diskSQLFiles, embeddedSQLFiles)
	}
}

func TestNewMigrationsDDLSafety(t *testing.T) {
	t.Chdir("../..")
	list, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}
	pattern := regexp.MustCompile(`^(\d+)_.*\.up\.sql$`)
	for _, entry := range list {
		match := pattern.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		version, err := strconv.Atoi(match[1])
		if err != nil {
			t.Fatalf("parse version %s: %v", entry.Name(), err)
		}
		// 历史基线 001..027 保持不可变，只对后续新增迁移强制在线 DDL 规则。
		if version <= 27 {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("migrations", entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		if violations := checkUpMigrationDDL(entry.Name(), string(raw)); len(violations) > 0 {
			t.Errorf("%s violated incremental DDL lint:\n  %s", entry.Name(), strings.Join(violations, "\n  "))
		}
	}
}

func TestCheckUpMigrationDDL(t *testing.T) {
	tests := []struct {
		name     string
		sql      string
		wantRule string
	}{
		{
			name: "concurrent index single statement passes",
			sql:  `-- add search index` + "\n" + `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_links_foo ON links (foo);`,
		},
		{
			name:     "concurrent index with second statement fails",
			sql:      "SET lock_timeout = '3s';\nCREATE INDEX CONCURRENTLY idx_links_foo ON links (foo);",
			wantRule: "concurrently-single-stmt",
		},
		{
			name:     "concurrent index ignore marker cannot bypass single statement rule",
			sql:      "-- ddl-lint:ignore concurrently-single-stmt: try bypass\nSET lock_timeout = '3s';\nCREATE INDEX CONCURRENTLY idx_links_foo ON links (foo);",
			wantRule: "concurrently-single-stmt",
		},
		{
			name: "concurrent drop index single statement passes",
			sql:  `DROP INDEX CONCURRENTLY IF EXISTS idx_links_foo;`,
		},
		{
			name:     "concurrent drop index with second statement fails",
			sql:      "SET lock_timeout = '3s';\nDROP INDEX CONCURRENTLY IF EXISTS idx_links_foo;",
			wantRule: "concurrently-single-stmt",
		},
		{
			name: "non-concurrent index on newly created table passes",
			sql: `CREATE TABLE domains (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    host TEXT NOT NULL
);
CREATE UNIQUE INDEX uq_domains_host ON domains (host);`,
		},
		{
			name:     "non-concurrent index on existing table fails",
			sql:      `CREATE INDEX idx_links_domain ON links (domain_id);`,
			wantRule: "index-concurrently",
		},
		{
			name:     "non-concurrent index with column named concurrently fails",
			sql:      `CREATE INDEX idx_links_concurrently_col ON links (concurrently);`,
			wantRule: "index-concurrently",
		},
		{
			name:     "non-concurrent index on existing table without ignore reason still fails",
			sql:      "-- ddl-lint:ignore index-concurrently:\nCREATE INDEX idx_links_domain ON links (domain_id);",
			wantRule: "index-concurrently",
		},
		{
			name: "non-concurrent index on existing table with explicit ignore reason passes",
			sql:  "-- ddl-lint:ignore index-concurrently: partitioned parent table requires ON ONLY + ATTACH\nCREATE INDEX idx_audit_foo ON ONLY audit_logs (tenant_id);",
		},
		{
			name: "comments mentioning drop or create index do not trigger",
			sql: `/* DROP TABLE links; CREATE INDEX idx_x ON links (code); */
-- ALTER TABLE links DROP COLUMN url;
ALTER TABLE links ADD COLUMN domain_id BIGINT;`,
		},
		{
			name:     "destructive drop column fails",
			sql:      `ALTER TABLE links DROP COLUMN old_col;`,
			wantRule: "destructive-ddl",
		},
		{
			name:     "destructive rename column fails",
			sql:      `ALTER TABLE links RENAME COLUMN old_col TO new_col;`,
			wantRule: "destructive-ddl",
		},
		{
			name:     "destructive drop table fails",
			sql:      `DROP TABLE IF EXISTS old_table;`,
			wantRule: "destructive-ddl",
		},
		{
			name: "destructive drop column with contract ignore reason passes",
			sql:  "-- ddl-lint:ignore destructive-ddl: contract phase after dual-write soak\nALTER TABLE links DROP COLUMN old_col;",
		},
		{
			name:     "constraint without NOT VALID fails",
			sql:      `ALTER TABLE links ADD CONSTRAINT ck_links_domain_positive CHECK (domain_id > 0);`,
			wantRule: "constraint-not-valid",
		},
		{
			name: "constraint with NOT VALID passes",
			sql:  `ALTER TABLE links ADD CONSTRAINT ck_links_domain_positive CHECK (domain_id > 0) NOT VALID;`,
		},
		{
			name: "constraint with ignore reason passes",
			sql:  "-- ddl-lint:ignore constraint-not-valid: tiny static lookup table\nALTER TABLE tenants ADD CONSTRAINT ck_tenants_plan CHECK (plan <> '');",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			violations := checkUpMigrationDDL("028_test.up.sql", tt.sql)
			if tt.wantRule == "" {
				if len(violations) != 0 {
					t.Fatalf("unexpected violations: %v", violations)
				}
				return
			}
			for _, v := range violations {
				if strings.Contains(v, tt.wantRule) {
					return
				}
			}
			t.Fatalf("violations = %v, want rule %q", violations, tt.wantRule)
		})
	}
}

type migrationPair struct {
	up   bool
	down bool
}

func readMigrationFiles(dir string) (map[int]migrationPair, []string, error) {
	list, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	pattern := regexp.MustCompile(`^(\d+)_.*\.(up|down)\.sql$`)
	out := map[int]migrationPair{}
	var sqlFiles []string
	for _, entry := range list {
		if entry.IsDir() {
			return nil, nil, fmt.Errorf("unexpected directory %s", entry.Name())
		}
		if entry.Name() == "embed.go" {
			continue
		}
		match := pattern.FindStringSubmatch(entry.Name())
		if match == nil {
			return nil, nil, fmt.Errorf("unexpected migration file %s", entry.Name())
		}
		sqlFiles = append(sqlFiles, entry.Name())
		version, err := strconv.Atoi(match[1])
		if err != nil {
			return nil, nil, err
		}
		pair := out[version]
		switch match[2] {
		case "up":
			if pair.up {
				return nil, nil, fmt.Errorf("duplicate up for version %d", version)
			}
			pair.up = true
		case "down":
			if pair.down {
				return nil, nil, fmt.Errorf("duplicate down for version %d", version)
			}
			pair.down = true
		}
		out[version] = pair
	}
	return out, sqlFiles, nil
}

var (
	reDDLIgnore               = regexp.MustCompile(`(?im)^\s*--\s*ddl-lint:ignore\s+([a-z0-9-]+)\s*:(.*)$`)
	reCreateTable             = regexp.MustCompile(`(?is)\bCREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([a-zA-Z_][a-zA-Z0-9_]*(?:\.[a-zA-Z_][a-zA-Z0-9_]*)?)`)
	reCreateIndex             = regexp.MustCompile(`(?is)\bCREATE\s+(?:UNIQUE\s+)?INDEX\b`)
	reIndexTable              = regexp.MustCompile(`(?is)\bCREATE\s+(?:UNIQUE\s+)?INDEX\b.*?\bON\s+(?:ONLY\s+)?([a-zA-Z_][a-zA-Z0-9_]*(?:\.[a-zA-Z_][a-zA-Z0-9_]*)?)`)
	reCreateIndexConcurrently = regexp.MustCompile(`(?is)\bCREATE\s+(?:UNIQUE\s+)?INDEX\s+CONCURRENTLY\b`)
	reDropIndexConcurrently   = regexp.MustCompile(`(?is)\bDROP\s+INDEX\s+CONCURRENTLY\b`)
	reDropTable               = regexp.MustCompile(`(?is)\bDROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?([a-zA-Z_][a-zA-Z0-9_]*(?:\.[a-zA-Z_][a-zA-Z0-9_]*)?)`)
	reAlterTable              = regexp.MustCompile(`(?is)\bALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:ONLY\s+)?([a-zA-Z_][a-zA-Z0-9_]*(?:\.[a-zA-Z_][a-zA-Z0-9_]*)?)`)
	reDestructiveAlt          = regexp.MustCompile(`(?i)\b(?:DROP\s+COLUMN|RENAME\s+TO|RENAME\s+COLUMN)\b`)
	reAddConstraint           = regexp.MustCompile(`(?is)\bADD\s+(?:CONSTRAINT\s+[a-zA-Z_][a-zA-Z0-9_]*\s+)?(?:CHECK|FOREIGN\s+KEY)\b`)
	reNotValid                = regexp.MustCompile(`(?i)\bNOT\s+VALID\b`)
	reDollarTagPrefix         = regexp.MustCompile(`^\$([A-Za-z_][A-Za-z0-9_]*)?\$`)
)

func checkUpMigrationDDL(name, sqlText string) []string {
	ignored := make(map[string]bool)
	for _, match := range reDDLIgnore.FindAllStringSubmatch(sqlText, -1) {
		rule := strings.ToLower(strings.TrimSpace(match[1]))
		reason := strings.TrimSpace(match[2])
		if reason != "" {
			ignored[rule] = true
		}
	}

	stmts := splitSQLStatements(sqlText)
	createdTables := make(map[string]bool)
	for _, stmt := range stmts {
		if m := reCreateTable.FindStringSubmatch(stmt); m != nil {
			createdTables[normalizeTableIdent(m[1])] = true
		}
	}

	var violations []string
	concurrentStmtCount := 0
	for _, stmt := range stmts {
		if reCreateIndex.MatchString(stmt) {
			hasConcurrently := reCreateIndexConcurrently.MatchString(stmt)
			if hasConcurrently {
				concurrentStmtCount++
			} else if !ignored["index-concurrently"] {
				table := ""
				if m := reIndexTable.FindStringSubmatch(stmt); m != nil {
					table = normalizeTableIdent(m[1])
				}
				if table == "" || !createdTables[table] {
					violations = append(violations, fmt.Sprintf("%s [index-concurrently]: CREATE INDEX on existing table %q must use CONCURRENTLY (or add '-- ddl-lint:ignore index-concurrently: <reason>')", name, table))
				}
			}
		}

		if reDropIndexConcurrently.MatchString(stmt) {
			concurrentStmtCount++
		}

		if m := reDropTable.FindStringSubmatch(stmt); m != nil {
			table := normalizeTableIdent(m[1])
			if !createdTables[table] && !ignored["destructive-ddl"] {
				violations = append(violations, fmt.Sprintf("%s [destructive-ddl]: DROP TABLE %q requires Expand-Contract review or '-- ddl-lint:ignore destructive-ddl: <reason>'", name, table))
			}
		}

		if m := reAlterTable.FindStringSubmatch(stmt); m != nil {
			table := normalizeTableIdent(m[1])
			if !createdTables[table] {
				if reDestructiveAlt.MatchString(stmt) && !ignored["destructive-ddl"] {
					violations = append(violations, fmt.Sprintf("%s [destructive-ddl]: destructive ALTER TABLE on %q requires '-- ddl-lint:ignore destructive-ddl: <reason>'", name, table))
				}
				if !ignored["constraint-not-valid"] {
					adds := len(reAddConstraint.FindAllStringIndex(stmt, -1))
					notValids := len(reNotValid.FindAllStringIndex(stmt, -1))
					if adds > notValids {
						violations = append(violations, fmt.Sprintf("%s [constraint-not-valid]: ADD CHECK/FOREIGN KEY on existing table %q must use NOT VALID + separate VALIDATE CONSTRAINT (or add '-- ddl-lint:ignore constraint-not-valid: <reason>')", name, table))
					}
				}
			}
		}
	}

	// CONCURRENTLY 与第二条语句同处一文件时，PG 会将整份简单查询包进隐式事务并当场报错，禁止绕过。
	if concurrentStmtCount > 0 && len(stmts) != 1 {
		violations = append(violations, fmt.Sprintf("%s [concurrently-single-stmt]: CONCURRENTLY index migration must contain exactly 1 statement, got %d", name, len(stmts)))
	}
	return violations
}

func normalizeTableIdent(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if _, after, ok := strings.Cut(s, "."); ok {
		s = after
	}
	return strings.Trim(s, `"`)
}

// splitSQLStatements 剥离注释（保留引号与 $$ 块内的分号语义）并按顶层分号拆分为非空 SQL 语句。
func splitSQLStatements(sqlText string) []string {
	var stmts []string
	var cur strings.Builder
	inSingle := false
	dollarTag := ""
	blockDepth := 0

	for i := 0; i < len(sqlText); {
		if blockDepth > 0 {
			if i+1 < len(sqlText) && sqlText[i] == '/' && sqlText[i+1] == '*' {
				blockDepth++
				i += 2
				continue
			}
			if i+1 < len(sqlText) && sqlText[i] == '*' && sqlText[i+1] == '/' {
				blockDepth--
				if blockDepth == 0 {
					cur.WriteByte(' ')
				}
				i += 2
				continue
			}
			i++
			continue
		}

		if inSingle {
			cur.WriteByte(sqlText[i])
			if sqlText[i] == '\'' {
				if i+1 < len(sqlText) && sqlText[i+1] == '\'' {
					cur.WriteByte(sqlText[i+1])
					i += 2
					continue
				}
				inSingle = false
			}
			i++
			continue
		}

		if dollarTag != "" {
			if strings.HasPrefix(sqlText[i:], dollarTag) {
				cur.WriteString(dollarTag)
				i += len(dollarTag)
				dollarTag = ""
				continue
			}
			cur.WriteByte(sqlText[i])
			i++
			continue
		}

		if i+1 < len(sqlText) && sqlText[i] == '-' && sqlText[i+1] == '-' {
			nl := strings.IndexByte(sqlText[i:], '\n')
			if nl < 0 {
				break
			}
			cur.WriteByte('\n')
			i += nl + 1
			continue
		}
		if i+1 < len(sqlText) && sqlText[i] == '/' && sqlText[i+1] == '*' {
			blockDepth = 1
			i += 2
			continue
		}
		if sqlText[i] == '\'' {
			inSingle = true
			cur.WriteByte(sqlText[i])
			i++
			continue
		}
		if sqlText[i] == '$' {
			if tag := reDollarTagPrefix.FindString(sqlText[i:]); tag != "" {
				dollarTag = tag
				cur.WriteString(tag)
				i += len(tag)
				continue
			}
		}
		if sqlText[i] == ';' {
			if s := strings.TrimSpace(cur.String()); s != "" {
				stmts = append(stmts, s)
			}
			cur.Reset()
			i++
			continue
		}
		cur.WriteByte(sqlText[i])
		i++
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		stmts = append(stmts, s)
	}
	return stmts
}
