# 有 .env 就加载，并导出给子进程。
-include .env
export

# 跳转进程读 ADDR（默认 :8080），管理进程读 CONSOLE_ADDR（默认 :8081），worker 读 WORKER_ADDR（默认关闭）。
# 不对 ADDR/CONSOLE_ADDR/WORKER_ADDR 做 ?= 赋值，避免 export 覆盖 config.yaml 中的 *.addr。
redirector_port := $(lastword $(subst :, ,$(or $(ADDR),:8080)))
console_port := $(lastword $(subst :, ,$(or $(CONSOLE_ADDR),:8081)))
worker_port := $(lastword $(subst :, ,$(or $(WORKER_ADDR),:8082)))
redirector_ops_port := $(if $(OPS_ADDR),$(lastword $(subst :, ,$(OPS_ADDR))),$(redirector_port))
console_ops_port := $(if $(CONSOLE_OPS_ADDR),$(lastword $(subst :, ,$(CONSOLE_OPS_ADDR))),$(console_port))

# 本地开发默认通过 air 热更新（改 .go 自动重编译重启）；传 HOT_RELOAD=0 可回退普通 go run。
HOT_RELOAD ?= 1
# 热更新模式默认跳过默认 5s 摘流等待，避免每次保存卡 5 秒或端口冲突；需演练摘流时传 DEV_DRAIN_DELAY=5s 或 HOT_RELOAD=0。
DEV_DRAIN_DELAY ?= 0s
AIR_VERSION ?= v1.67.4
GOLANGCI_LINT_VERSION ?= v2.15.0
GOVULNCHECK_VERSION ?= v1.9.0
LEFTHOOK_VERSION ?= v2.2.4

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short=12 HEAD 2>/dev/null || echo unknown)
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
BUILD_LDFLAGS := -X ori/internal/platform/buildinfo.Version=$(VERSION) -X ori/internal/platform/buildinfo.Commit=$(COMMIT) -X ori/internal/platform/buildinfo.BuildTime=$(BUILD_TIME)

# 让 make lint 能找到 go install 安装到 GOPATH/bin 的工具。
export PATH := $(shell go env GOPATH)/bin:$(PATH)

.PHONY: help install-air check-air install-lint install-hooks run-redirector run-console run-worker build clean console migrate test test-unit cover vet lint fmt fmt-check mod-check docker-version-check shellcheck doc-check vulncheck check arch-check verify selfcheck deploy-check \
	test-db test-integration smoke deps-up up stack demo tracing prometheus prometheus-config grafana down psql redis-cli \
	web-install web-gen-api web-dev web-build web-fmt web-fmt-check web-lint web-test web-check

help: ## 列出所有命令
	@grep -hE '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F ':.*## ' '{printf "  %-18s %s\n", $$1, $$2}'

install-air: ## 安装本地 Go 热更新工具 air（安装到 GOPATH/bin，不污染 go.mod）
	go install github.com/air-verse/air@$(AIR_VERSION)

install-lint: ## 安装与 CI 一致的 golangci-lint 到 GOPATH/bin
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

install-hooks: ## 安装本地 Git Hooks 工具 lefthook 并注册钩子
	go install github.com/evilmartians/lefthook/v2@$(LEFTHOOK_VERSION)
	lefthook install

check-air:
	@if [ "$(HOT_RELOAD)" = "1" ] && ! command -v air >/dev/null 2>&1; then \
		echo "未找到 air，请先运行: make install-air（或传 HOT_RELOAD=0 使用普通 go run）" >&2; \
		exit 1; \
	fi

ifeq ($(HOT_RELOAD),1)
run-redirector: check-air ## 启动跳转进程（ADDR，默认 :8080；默认热更新，HOT_RELOAD=0 关闭）
	DRAIN_DELAY=$(DEV_DRAIN_DELAY) air \
		--tmp_dir tmp/air/redirector \
		--build.include_dir cmd/redirector --build.include_dir internal \
		--build.cmd "go build -o ./tmp/air/redirector/app ./cmd/redirector" \
		--build.entrypoint ./tmp/air/redirector/app \
		$(if $(strip $(ARGS)),-- $(strip $(ARGS)))

run-console: check-air ## 启动管理进程（CONSOLE_ADDR，默认 :8081；默认热更新，HOT_RELOAD=0 关闭）
	DRAIN_DELAY=$(DEV_DRAIN_DELAY) air \
		--tmp_dir tmp/air/console \
		--build.include_dir cmd/console --build.include_dir internal \
		--build.cmd "go build -o ./tmp/air/console/app ./cmd/console" \
		--build.entrypoint ./tmp/air/console/app \
		-- $(strip serve $(ARGS))

run-worker: check-air ## 启动后台任务进程（异步风控/Webhook/清理；默认热更新，HOT_RELOAD=0 关闭）
	air \
		--tmp_dir tmp/air/worker \
		--build.include_dir cmd/console --build.include_dir internal \
		--build.cmd "go build -o ./tmp/air/worker/app ./cmd/console" \
		--build.entrypoint ./tmp/air/worker/app \
		-- $(strip worker $(ARGS))
else
run-redirector:
	go run ./cmd/redirector $(ARGS)

run-console:
	go run ./cmd/console $(strip serve $(ARGS))

run-worker:
	go run ./cmd/console $(strip worker $(ARGS))
endif

build: ## 编译到 bin/redirector、bin/console、bin/migrate 和 bin/ori-mcp
	go build -ldflags "$(BUILD_LDFLAGS)" -o bin/redirector ./cmd/redirector
	go build -ldflags "$(BUILD_LDFLAGS)" -o bin/console ./cmd/console
	go build -ldflags "$(BUILD_LDFLAGS)" -o bin/migrate ./cmd/migrate
	go build -ldflags "$(BUILD_LDFLAGS)" -o bin/ori-mcp ./cmd/ori-mcp

clean: ## 清理本地编译产物、残留测试二进制与临时目录
	rm -rf bin tmp *.test scripts/__pycache__ deploy/alertmanager/__pycache__

console: ## 运维命令。例如 make console ARGS="key issue --name acme"
	go run ./cmd/console $(ARGS)

migrate: ## 把 DATABASE_URL 迁到最新。只允许 ori 库
	go run ./cmd/migrate up

test: ## 跑全部测试，使用当前 .env 里的 TEST_*（带竞争检测，不使用缓存）
	go test -race -count=1 ./...

test-unit: ## 只跑不依赖 PostgreSQL/Redis 的测试
	TEST_DATABASE_URL= TEST_REDIS_URL= go test -race -count=1 ./...
	TEST_DATABASE_URL= TEST_REDIS_URL= go test -race -tags devtest -count=1 ./cmd/console

cover: ## 测试覆盖率
	go test -cover ./...

vet: ## 静态检查
	go vet ./...

lint: ## 完整静态检查（需要先安装 golangci-lint）
	golangci-lint run ./...

fmt: ## 格式化代码
	gofmt -w .

fmt-check: ## 检查格式，不修改文件（CI 和 agent 用）
	@files="$$(gofmt -l .)"; \
	if [ -n "$$files" ]; then \
		echo "gofmt 需要处理这些文件：" >&2; \
		echo "$$files" >&2; \
		echo "运行 make fmt 后重试" >&2; \
		exit 1; \
	fi

mod-check: ## 校验 go.mod 与 go.sum 已 tidy
	go mod tidy -diff

docker-version-check: ## 校验 Dockerfile 与 go.mod / web/.nvmrc 的工具链版本一致
	@go_ver=$$(awk '/^go / {print $$2; exit}' go.mod); \
	docker_ver=$$(awk -F= '/^ARG GO_VERSION=/ {print $$2; exit}' Dockerfile); \
	if [ "$$go_ver" != "$$docker_ver" ]; then \
		echo "Dockerfile GO_VERSION=$$docker_ver 与 go.mod go=$$go_ver 不一致" >&2; \
		exit 1; \
	fi; \
	node_ver=$$(tr -d '[:space:]' < web/.nvmrc); \
	docker_node_ver=$$(awk -F= '/^ARG NODE_VERSION=/ {print $$2; exit}' Dockerfile); \
	if [ "$$node_ver" != "$$docker_node_ver" ]; then \
		echo "Dockerfile NODE_VERSION=$$docker_node_ver 与 web/.nvmrc=$$node_ver 不一致" >&2; \
		exit 1; \
	fi

shellcheck: ## 使用 shellcheck 检查 scripts/*.sh 与 deploy/alertmanager/render-config.sh
	shellcheck -S warning scripts/prepare-test-db.sh scripts/smoke.sh scripts/doc-check.sh scripts/deploy-prod.sh scripts/backup-pg.sh scripts/restore-pg.sh deploy/alertmanager/render-config.sh

doc-check: ## 检查 Markdown 链接、目录索引与 ADR 引用约束
	./scripts/doc-check.sh

vulncheck: ## 扫描 Go 依赖与标准库可达漏洞
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

check: fmt-check vet test-unit ## 快速检查：格式、vet、单测（不启动依赖）

arch-check: ## 校验公开面与底座包的静态依赖边界
	@set -eu; \
	check_absent() { \
		pkg=$$1; shift; \
		self=$$(go list "$$pkg"); \
		deps=$$(go list -deps "$$pkg"); \
		deps=$$(printf '%s\n' "$$deps" | grep -Fxv "$$self" || true); \
		for forbid in "$$@"; do \
			if printf '%s\n' "$$deps" | grep -Eq "$$forbid"; then \
				echo "arch-check 失败: $$pkg 不应依赖 $$forbid" >&2; \
				exit 1; \
			fi; \
		done; \
	}; \
	check_direct_absent() { \
		pkg=$$1; shift; \
		imports=$$(go list -f '{{join .Imports "\n"}}' "$$pkg"); \
		for forbid in "$$@"; do \
			if printf '%s\n' "$$imports" | grep -Eq "$$forbid"; then \
				echo "arch-check 失败: $$pkg 不应直接引入 $$forbid" >&2; \
				exit 1; \
			fi; \
		done; \
	}; \
	check_internal_allow() { \
		pkg=$$1; shift; \
		self=$$(go list "$$pkg"); \
		deps=$$(go list -deps "$$pkg"); \
		bad=$$(printf '%s\n' "$$deps" | grep -Fxv "$$self" | grep -E '^ori/internal/' || true); \
		if [ "$$#" -gt 0 ]; then \
			for allow in "$$@"; do \
				if [ -z "$$bad" ]; then break; fi; \
				bad=$$(printf '%s\n' "$$bad" | grep -Fxv "$$allow" || true); \
			done; \
		fi; \
		if [ -n "$$bad" ]; then \
			echo "arch-check 失败: $$pkg 出现未允许的 internal 依赖:" >&2; \
			printf '%s\n' "$$bad" >&2; \
			exit 1; \
		fi; \
	}; \
	for p in $$(go list ./internal/platform/...); do \
		bad=$$(go list -deps "$$p" | grep -E '^ori/internal/' | grep -Ev '^ori/internal/platform(/|$$)' || true); \
		if [ -n "$$bad" ]; then \
			echo "arch-check 失败: $$p 属于纯技术底座，不应依赖业务包:" >&2; \
			printf '%s\n' "$$bad" >&2; \
			exit 1; \
		fi; \
	done; \
	check_absent ./cmd/redirector \
		'^ori/internal/(console|identity|risk|audit|pgtx|webhook|sse|bulkimport|mcpserver)(/|$$)' \
		'^ori/internal/analytics$$' \
		'^ori/internal/analytics/olap(/|$$)' \
		'^ori/internal/link/(linkpg|linkapi|linkmem|domainjob)(/|$$)' \
		'^ori/internal/platform/(job|safehttp|mailer|sms|events|chaos)(/|$$)' \
		'^github\.com/ClickHouse/clickhouse-go' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/platform/csvx; \
	check_absent ./internal/platform/csvx \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/prometheus/' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2' \
		'^go\.opentelemetry\.io/'; \
	check_internal_allow ./internal/platform/buildinfo; \
	check_absent ./internal/platform/buildinfo \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/prometheus/' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2' \
		'^go\.opentelemetry\.io/'; \
	check_internal_allow ./internal/platform/logx; \
	check_absent ./internal/platform/logx \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/prometheus/' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/platform/httpx \
		ori/internal/platform/logx; \
	check_internal_allow ./internal/platform/config \
		ori/internal/platform/logx \
		ori/internal/platform/pgdb; \
	check_internal_allow ./internal/platform/safehttp \
		ori/internal/platform/ratelimit; \
	check_internal_allow ./internal/platform/pgdb; \
	check_absent ./internal/platform/pgdb \
		'^github\.com/redis/go-redis' \
		'^github\.com/prometheus/' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/platform/redisdb; \
	check_absent ./internal/platform/redisdb \
		'^github\.com/jackc/pgx' \
		'^github\.com/prometheus/' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2' \
		'^go\.opentelemetry\.io/'; \
	check_internal_allow ./internal/analytics/click \
		ori/internal/link; \
	check_absent ./internal/analytics/click \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/ClickHouse/clickhouse-go' \
		'^github\.com/twmb/franz-go' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/analytics/clickkafka \
		ori/internal/analytics/click \
		ori/internal/link; \
	check_absent ./internal/analytics/clickkafka \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/ClickHouse/clickhouse-go' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_absent ./internal/analytics/olap \
		'^ori/internal/(webhook|risk|sse|bulkimport|mcpserver)(/|$$)' \
		'^ori/internal/link/(linkpg|linkapi|linkcache|linkmetrics|linkmem|domainjob)(/|$$)' \
		'^ori/internal/platform/chaos(/|$$)' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/mcpserver \
		ori/internal/platform/buildinfo; \
	check_absent ./internal/mcpserver \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/ClickHouse/clickhouse-go' \
		'^github\.com/twmb/franz-go' \
		'^github\.com/prometheus/' \
		'^github\.com/coreos/go-oidc' \
		'^go\.opentelemetry\.io/'; \
	check_direct_absent ./internal/mcpserver \
		'^golang\.org/x/oauth2'; \
	check_absent ./internal/mcpserver/mcpapi \
		'^github\.com/jackc/pgx' \
		'^github\.com/ClickHouse/clickhouse-go' \
		'^github\.com/twmb/franz-go' \
		'^github\.com/coreos/go-oidc' \
		'^ori/internal/(pgtx|webhook|risk|sse|bulkimport|analytics)(/|$$)' \
		'^ori/internal/console/consolepg(/|$$)' \
		'^ori/internal/audit/(auditpg|auditapi)(/|$$)' \
		'^ori/internal/identity/(identitypg|identityapi|invitejob)(/|$$)' \
		'^ori/internal/link(/|$$)'; \
	check_direct_absent ./internal/mcpserver/mcpapi \
		'^github\.com/redis/go-redis' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./cmd/ori-mcp \
		ori/internal/mcpserver \
		ori/internal/platform/buildinfo; \
	check_absent ./cmd/ori-mcp \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/ClickHouse/clickhouse-go' \
		'^github\.com/twmb/franz-go' \
		'^ori/internal/platform/chaos(/|$$)'; \
	check_internal_allow ./internal/link; \
	check_absent ./internal/link \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/prometheus/' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/link/redirect \
		ori/internal/platform/pgdb \
		ori/internal/link \
		ori/internal/analytics/click; \
	check_absent ./internal/link/redirect \
		'^github\.com/redis/go-redis' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/link/linkcache \
		ori/internal/link \
		ori/internal/platform/logx; \
	check_absent ./internal/link/linkcache \
		'^github\.com/jackc/pgx' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/link/linkmetrics \
		ori/internal/link; \
	check_absent ./internal/link/linkmetrics \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/link/linkmem \
		ori/internal/link; \
	check_absent ./internal/link/linkmem \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/prometheus/' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2' \
		'^go\.opentelemetry\.io/'; \
	check_internal_allow ./internal/link/linkpg \
		ori/internal/audit \
		ori/internal/link \
		ori/internal/link/redirect \
		ori/internal/analytics/click \
		ori/internal/platform/pgdb \
		ori/internal/pgtx \
		ori/internal/tenant; \
	check_absent ./internal/link/linkpg \
		'^github\.com/redis/go-redis' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_direct_absent ./internal/link/linkpg \
		'^github\.com/prometheus/'; \
	check_absent ./internal/link/linkapi \
		'^ori/internal/(pgtx|webhook|risk|sse|bulkimport)(/|$$)' \
		'^ori/internal/platform/(pgdb|job|mailer|sms|safehttp|events)(/|$$)' \
		'^ori/internal/analytics(/|$$)' \
		'^ori/internal/console/consolepg(/|$$)' \
		'^ori/internal/audit/(auditpg|auditapi)(/|$$)' \
		'^ori/internal/identity/(identitypg|identityapi|invitejob)(/|$$)' \
		'^ori/internal/link/(redirect|linkcache|linkmetrics|linkmem|linkpg)(/|$$)'; \
	check_internal_allow ./internal/identity \
		ori/internal/tenant \
		ori/internal/platform/logx; \
	check_absent ./internal/identity \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2' \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis'; \
	check_internal_allow ./internal/platform/ratelimit; \
	check_absent ./internal/platform/ratelimit \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/prometheus/' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/platform/ratelimit/redisrl \
		ori/internal/platform/ratelimit; \
	check_absent ./internal/platform/ratelimit/redisrl \
		'^github\.com/jackc/pgx' \
		'^github\.com/prometheus/' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2' \
		'^go\.opentelemetry\.io/'; \
	check_absent ./cmd/console \
		'^ori/internal/platform/chaos(/|$$)'; \
	check_absent ./cmd/migrate \
		'^ori/internal/platform/chaos(/|$$)'; \
	check_internal_allow ./internal/platform/chaos; \
	check_internal_allow ./internal/platform/mailer; \
	check_absent ./internal/platform/mailer \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/platform/tracex; \
	for p in $$(go list ./internal/... | grep -Fxv 'ori/internal/platform/tracex'); do \
		check_absent "$$p" '^go\.opentelemetry\.io/otel/(sdk|exporters)(/|$$)'; \
	done; \
	for p in ./internal/platform/ratelimit ./internal/platform/safehttp ./internal/platform/mailer ./internal/link ./internal/tenant ./internal/audit; do \
		check_absent "$$p" '^go\.opentelemetry\.io/'; \
	done; \
	for p in ./internal/platform/config ./internal/identity ./internal/platform/sms; do \
		check_direct_absent "$$p" '^go\.opentelemetry\.io/'; \
	done; \
	check_internal_allow ./internal/platform/sms \
		ori/internal/platform/safehttp \
		ori/internal/platform/ratelimit \
		ori/internal/platform/logx; \
	check_absent ./internal/platform/sms \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/platform/events; \
	check_absent ./internal/platform/events \
		'^github\.com/jackc/pgx' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2' \
		'^go\.opentelemetry\.io/'; \
	check_internal_allow ./internal/pgtx \
		ori/internal/platform/pgdb \
		ori/internal/audit \
		ori/internal/tenant; \
	check_absent ./internal/pgtx \
		'^github\.com/redis/go-redis' \
		'^github\.com/prometheus/' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/platform/job \
		ori/internal/platform/logx; \
	check_absent ./internal/platform/job \
		'^github\.com/jackc/pgx' \
		'^github\.com/redis/go-redis' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/platform/job/jobpg \
		ori/internal/platform/job \
		ori/internal/platform/pgdb \
		ori/internal/platform/logx; \
	check_absent ./internal/platform/job/jobpg \
		'^github\.com/redis/go-redis' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/audit/auditpg \
		ori/internal/audit \
		ori/internal/platform/pgdb \
		ori/internal/pgtx \
		ori/internal/tenant; \
	check_absent ./internal/audit/auditpg \
		'^github\.com/redis/go-redis' \
		'^github\.com/prometheus/' \
		'^github\.com/coreos/go-oidc' \
		'^golang\.org/x/oauth2'; \
	check_absent ./internal/audit/auditapi \
		'^ori/internal/(pgtx|webhook|risk|sse)(/|$$)' \
		'^ori/internal/platform/(pgdb|job|events)(/|$$)' \
		'^ori/internal/analytics$$' \
		'^ori/internal/console/consolepg(/|$$)' \
		'^ori/internal/audit/auditpg(/|$$)' \
		'^ori/internal/link/(redirect|linkcache|linkmetrics|linkmem|linkpg|linkapi)(/|$$)'; \
	check_direct_absent ./internal/audit/auditapi \
		'^ori/internal/platform/safehttp(/|$$)'; \
	check_internal_allow ./internal/identity/identitypg \
		ori/internal/audit \
		ori/internal/identity \
		ori/internal/platform/logx \
		ori/internal/platform/pgdb \
		ori/internal/pgtx \
		ori/internal/tenant; \
	check_absent ./internal/identity/identitypg \
		'^github\.com/(redis/go-redis|prometheus/|coreos/go-oidc)' \
		'^golang\.org/x/oauth2'; \
	check_internal_allow ./internal/identity/invitejob \
		ori/internal/audit \
		ori/internal/identity \
		ori/internal/platform/job \
		ori/internal/platform/logx \
		ori/internal/platform/mailer \
		ori/internal/platform/pgdb \
		ori/internal/pgtx \
		ori/internal/tenant; \
	check_absent ./internal/identity/invitejob \
		'^github\.com/(redis/go-redis|coreos/go-oidc)' \
		'^golang\.org/x/oauth2'; \
	check_absent ./internal/identity/identityapi \
		'^ori/internal/(pgtx|webhook|risk|sse)(/|$$)' \
		'^ori/internal/platform/(pgdb|job|events)(/|$$)' \
		'^ori/internal/analytics$$' \
		'^ori/internal/console/consolepg(/|$$)' \
		'^ori/internal/audit/(auditpg|auditapi)(/|$$)' \
		'^ori/internal/identity/(identitypg|invitejob)(/|$$)' \
		'^ori/internal/link(/|$$)'; \
	check_direct_absent ./internal/identity/identityapi \
		'^ori/internal/platform/safehttp(/|$$)'; \
	check_absent ./internal/console \
		'^ori/internal/(pgtx|webhook|risk|sse)(/|$$)' \
		'^ori/internal/platform/(pgdb|job|mailer|sms|safehttp|events)(/|$$)' \
		'^ori/internal/analytics(/|$$)' \
		'^ori/internal/console/consolepg(/|$$)' \
		'^ori/internal/audit/(auditpg|auditapi)(/|$$)' \
		'^ori/internal/identity/(identitypg|identityapi|invitejob)(/|$$)' \
		'^ori/internal/link(/|$$)'; \
	check_absent ./internal/console/consolepg \
		'^ori/internal/(webhook|risk|sse)(/|$$)' \
		'^ori/internal/platform/(job|events)(/|$$)' \
		'^ori/internal/analytics$$' \
		'^ori/internal/audit/(auditpg|auditapi)(/|$$)' \
		'^ori/internal/identity/(identitypg|identityapi|invitejob)(/|$$)' \
		'^ori/internal/link/(redirect|linkcache|linkmetrics|linkmem|linkpg|linkapi)(/|$$)'; \
	check_absent ./internal/analytics \
		'^ori/internal/(webhook|risk|sse)(/|$$)' \
		'^ori/internal/platform/events(/|$$)' \
		'^ori/internal/link/(linkpg|linkapi|linkcache|linkmetrics|linkmem)(/|$$)'; \
	check_direct_absent ./internal/analytics \
		'^ori/internal/platform/safehttp(/|$$)'; \
	check_absent ./internal/sse \
		'^ori/internal/(pgtx|webhook|risk)(/|$$)' \
		'^ori/internal/platform/pgdb(/|$$)' \
		'^ori/internal/analytics$$' \
		'^ori/internal/link/(redirect|linkcache|linkmetrics|linkmem|linkpg|linkapi)(/|$$)'; \
	check_absent ./internal/risk \
		'^ori/internal/(console|webhook|sse|analytics)(/|$$)' \
		'^ori/internal/link/(linkpg|linkapi|linkmetrics|linkmem|redirect)(/|$$)'; \
	check_absent ./internal/webhook \
		'^ori/internal/(risk|sse|analytics)(/|$$)' \
		'^ori/internal/platform/(mailer|sms)(/|$$)' \
		'^ori/internal/audit/(auditpg|auditapi)(/|$$)' \
		'^ori/internal/identity/(identitypg|identityapi|invitejob)(/|$$)' \
		'^ori/internal/link/(redirect|linkcache|linkmetrics|linkmem|linkpg|linkapi)(/|$$)'; \
	echo "arch-check: ok"

verify: check arch-check doc-check mod-check docker-version-check lint build ## 完整代码检查：check + arch-check + doc-check + mod-check + docker-version-check + golangci-lint + build

deps-up: ## 只启动 compose 的 PostgreSQL、Redis 和 Dex（本机已有依赖时不要执行）
	docker compose up -d --wait postgres redis dex

test-db: ## 创建测试库（如不存在）、重建 schema 并执行迁移
	./scripts/prepare-test-db.sh

test-integration: test-db ## 跑全部测试，包含需要 PostgreSQL/Redis 的集成测试
	go test -race -count=1 ./...

smoke: test-db build ## 启动真实进程做冒烟测试（独立端口，使用测试库）
	go build -tags devtest -ldflags "$(BUILD_LDFLAGS)" -o bin/console-smoke ./cmd/console
	CONSOLE_BIN=./bin/console-smoke ./scripts/smoke.sh

selfcheck: ## agent 自测：完整检查、集成测试和冒烟
	$(MAKE) verify
	$(MAKE) test-integration
	$(MAKE) smoke

stack: ## 构建并启动可选应用栈（profile app，不随 up 启动）
	docker compose up -d --wait postgres redis
	docker compose --profile app up -d --build --wait redirector console worker gateway

demo: ## 一键构建并启动完整演示环境（含预置演示数据与一键登录，访问 http://127.0.0.1:28088）
	docker compose up -d --wait postgres redis
	DEMO_WEBHOOK_SECRET_KEY="$${DEMO_WEBHOOK_SECRET_KEY:-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef}" \
		docker compose --profile demo up -d --build --wait migrate demo-seed redirector demo-console worker demo-gateway
	@echo ""
	@echo "Ori 演示环境已就绪："
	@echo "  控制台与短链入口: http://127.0.0.1:$${STACK_GATEWAY_PORT:-28088}"
	@echo "  演示登录账号 (一键免密体验):"
	@echo "    - Owner : demo-owner@ori.local"
	@echo "    - Admin : demo-admin@ori.local"
	@echo "    - Member: demo-member@ori.local"
	@echo "  重置演示数据: docker compose --profile demo run --rm demo-seed console demo seed --reset"

up: prometheus-config ## 启动 PostgreSQL、Redis、Dex 和 Prometheus
	docker compose up -d --wait postgres redis dex
	docker compose up -d --force-recreate --no-deps prometheus

prometheus-config: ## 按两个监听地址生成 Prometheus 抓取配置
	@mkdir -p deploy
	@{ \
		printf '%s\n' '# 由 make 生成。端口来自 ADDR 和 CONSOLE_ADDR。'; \
		printf '%s\n' 'global:'; \
		printf '%s\n' '  scrape_interval: 5s'; \
		printf '%s\n' '  scrape_timeout: 4s'; \
		printf '%s\n' '  evaluation_interval: 15s'; \
		printf '%s\n' ''; \
		printf '%s\n' 'rule_files:'; \
		printf '%s\n' '  - alerts.yml'; \
		printf '%s\n' ''; \
		printf '%s\n' 'alerting:'; \
		printf '%s\n' '  alertmanagers:'; \
		printf '%s\n' '    - static_configs:'; \
		printf '%s\n' '        - targets:'; \
		printf '%s\n' '            - alertmanager:9093'; \
		printf '%s\n' ''; \
		printf '%s\n' 'scrape_configs:'; \
		printf '%s\n' '  - job_name: redirector'; \
		printf '%s\n' '    static_configs:'; \
		printf '%s\n' '      - targets:'; \
		printf '%s\n' '          - host.docker.internal:$(redirector_ops_port)'; \
		printf '%s\n' '  - job_name: console'; \
		printf '%s\n' '    static_configs:'; \
		printf '%s\n' '      - targets:'; \
		printf '%s\n' '          - host.docker.internal:$(console_ops_port)'; \
		printf '%s\n' '  - job_name: worker'; \
		printf '%s\n' '    static_configs:'; \
		printf '%s\n' '      - targets:'; \
		printf '%s\n' '          - host.docker.internal:$(worker_port)'; \
	} > deploy/prometheus.local.yml

prometheus: prometheus-config ## 启动本地 Prometheus，抓取端口跟随 ADDR / CONSOLE_ADDR
	docker compose up -d --force-recreate --no-deps prometheus

grafana: prometheus ## 启动本地 Loki、Alloy、Alertmanager 与 Grafana 并自动加载看板（http://127.0.0.1:3000）
	docker compose --profile observability up -d loki alloy alertmanager-feishu alertmanager grafana

deploy-check: ## 校验生产/本地 Compose、K8s Kustomize、生产配置模板、Alertmanager 渲染与全部 Grafana 看板 JSON
	docker compose --profile app --profile observability config --quiet
	docker compose -f deploy/prod/docker-compose.prod.yml --env-file deploy/prod/.env.prod.example --profile local-db --profile observability config --quiet
	kubectl kustomize deploy/k8s >/dev/null
	@expected_img=$$(awk -F= '/^ORI_IMAGE=/{print $$2; exit}' deploy/prod/.env.prod.example); \
	test -n "$$expected_img" || { echo "deploy-check: missing ORI_IMAGE in deploy/prod/.env.prod.example" >&2; exit 1; }; \
	grep -qF 'image: $${ORI_IMAGE:?ORI_IMAGE is required}' deploy/prod/docker-compose.prod.yml || { echo "deploy-check: docker-compose.prod.yml must require ORI_IMAGE without hardcoded tag" >&2; exit 1; }; \
	if grep -Eq 'ghcr\.io/by-allen/ori:' deploy/prod/docker-compose.prod.yml; then echo "deploy-check: docker-compose.prod.yml must not hardcode image tag" >&2; exit 1; fi; \
	for f in deploy/k8s/redirector.yaml deploy/k8s/console.yaml deploy/k8s/worker.yaml; do \
		grep -qE '^[[:space:]]*image: ghcr\.io/by-allen/ori$$' "$$f" || { echo "deploy-check: $$f must use untagged image ghcr.io/by-allen/ori" >&2; exit 1; }; \
	done; \
	grep -qF "image: $$expected_img" deploy/k8s/job-migrate.yaml || { echo "deploy-check: job-migrate.yaml image != $$expected_img" >&2; exit 1; }; \
	k8s_imgs=$$(kubectl kustomize deploy/k8s | awk '/image: ghcr\.io\/by-allen\/ori:/{print $$2}'); \
	test -n "$$k8s_imgs" || { echo "deploy-check: no ori images found in kustomize output" >&2; exit 1; }; \
	for img in $$k8s_imgs; do \
		if [ "$$img" != "$$expected_img" ]; then \
			echo "deploy-check: kustomize image $$img != $$expected_img" >&2; exit 1; \
		fi; \
	done
	for f in deploy/grafana/dashboards/*.json; do python3 -m json.tool "$$f" >/dev/null; done
	python3 -B -m unittest discover -s deploy/alertmanager -p 'test_*.py'
	python3 -B -m unittest discover -s scripts -p 'test_*.py'
	env -i PATH="$$PATH" HOME="$$HOME" GOPATH="$$(go env GOPATH)" GOCACHE="$$(go env GOCACHE)" DATABASE_URL=postgres://ori:ori@127.0.0.1:5432/ori?sslmode=disable go run ./cmd/console config dump --config deploy/prod/config.prod.yaml >/dev/null
	@echo "deploy-check: ok"

tracing: ## 启动可选本地 Jaeger（UI :16686，OTLP HTTP :4318）
	docker compose --profile tracing up -d jaeger

down: ## 停止依赖（数据保留；加 -v 才会清空）
	docker compose down

psql: ## 进入 PostgreSQL 命令行
	docker compose exec postgres psql -U ori -d ori

redis-cli: ## 进入 Redis 命令行
	docker compose exec redis redis-cli

web-install: ## 安装最小前端控制台依赖（需要 Node.js 与 pnpm）
	pnpm --dir web install

web-gen-api: ## 从 api/openapi.yaml 生成前端 OpenAPI TypeScript 类型定义
	pnpm --dir web run gen:api

web-dev: ## 启动前端开发服务器（同源代理到 console 与 redirector）
	VITE_CONSOLE_ORIGIN=http://127.0.0.1:$(console_port) VITE_REDIRECTOR_ORIGIN=http://127.0.0.1:$(redirector_port) pnpm --dir web dev

web-build: ## 类型检查并构建前端静态产物到 web/dist
	pnpm --dir web build

web-fmt: ## 使用 Prettier 格式化前端代码
	pnpm --dir web fmt

web-fmt-check: ## 检查前端代码格式（不修改文件）
	pnpm --dir web fmt:check

web-lint: ## 前端 ESLint 静态检查（含 react-hooks 与 TypeScript 规则）
	pnpm --dir web lint

web-test: ## 运行前端 Vitest + Testing Library 组件测试
	pnpm --dir web test

web-check: ## 前端完整检查：prettier + tsc + eslint + vitest + build
	pnpm --dir web check
