package identity

import "time"

// IdempotencyScope 表示幂等键所属的隔离作用域（ADR 0043）。
type IdempotencyScope string

const (
	// IdempotencyScopeTenant 用于组织作用域写接口（如 POST /api/v1/links、/api/v1/tags）。
	IdempotencyScopeTenant IdempotencyScope = "tenant"
	// IdempotencyScopeUser 用于尚未归属特定组织的纯用户作用域写接口（如 POST /api/v1/orgs）。
	IdempotencyScopeUser IdempotencyScope = "user"
)

// IdempotencyOutcome 表示 BeginIdempotency 抢占或匹配已有记录的结果状态。
type IdempotencyOutcome string

const (
	// IdempotencyOutcomeAcquired 表示当前请求成功拿到 in_progress 租约，应继续执行业务逻辑。
	IdempotencyOutcomeAcquired IdempotencyOutcome = "acquired"
	// IdempotencyOutcomeCompleted 表示相同键与请求摘要已成功完成，可直接重放持久化响应。
	IdempotencyOutcomeCompleted IdempotencyOutcome = "completed"
	// IdempotencyOutcomeInProgress 表示相同键且同请求摘要仍在执行中（未过期）。
	IdempotencyOutcomeInProgress IdempotencyOutcome = "in_progress"
	// IdempotencyOutcomeHashMismatch 表示相同作用域+键+路由被复用了不同的请求体摘要。
	IdempotencyOutcomeHashMismatch IdempotencyOutcome = "hash_mismatch"
)

// IdempotencyBeginParams 描述开始或查询一次幂等执行所需的作用域与摘要。
type IdempotencyBeginParams struct {
	ScopeKind   IdempotencyScope
	ScopeID     int64
	MethodRoute string
	KeyHash     []byte
	RequestHash []byte
	LeaseTTL    time.Duration
}

// IdempotencyResponse 描述幂等完成时持久化的 2xx 响应快照（仅保存白名单响应头）。
type IdempotencyResponse struct {
	StatusCode int
	Headers    map[string]string
	Body       []byte
}

// IdempotencyBeginResult 返回幂等开始判定结果及重放快照或本次占用的 RecordID。
type IdempotencyBeginResult struct {
	Outcome  IdempotencyOutcome
	RecordID int64
	Response *IdempotencyResponse
}
