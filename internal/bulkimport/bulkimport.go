// Package bulkimport 实现租户 CSV 批量导入短链异步作业、行级失败明细、SSE 进度推送与 HTTP 控制面模块。
package bulkimport

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"ori/internal/link"
)

const (
	// MaxCSVBytes 限制单次 CSV 上传请求体与存储源文上限（2 MiB）。
	MaxCSVBytes = 2 << 20
	// MaxImportRows 限制单个导入作业最多包含的数据行数（不含表头）。
	MaxImportRows = 5000
	// MaxActiveJobsPerTenant 限制单个租户同时处于 pending 或 running 的导入作业并发数。
	MaxActiveJobsPerTenant = 3
	// DefaultChunkSize 是后台 worker 每次事务内分块校验并批量写入的行数。
	DefaultChunkSize = 200
	// MaxChunksPerWorkerRun 限制单次队列任务执行连续处理的最大分块数，超出后让渡租约重新排队。
	MaxChunksPerWorkerRun = 10
	// DefaultStaleTimeout 是活跃导入任务长时间无进展后被周期任务标记失败的超时阈值。
	DefaultStaleTimeout = time.Hour
	// DefaultRetention 是终态导入任务及其行级错误明细的默认保留时长。
	DefaultRetention = 30 * 24 * time.Hour
	// MaxFilenameBytes 限制上传文件名持久化的最大 UTF-8 字节长度。
	MaxFilenameBytes = 255
	// DefaultImportFilename 在调用方未提供 filename 参数时使用。
	DefaultImportFilename = "import.csv"

	maxStoredURLLen   = 4096
	maxStoredFieldLen = 512
	maxErrorCodeLen   = 64
	maxErrorMsgLen    = 512
	maxJobErrorMsgLen = 1024
)

// 模块对外暴露的稳定机器可读错误码。
const (
	CodeImportJobNotFound         = "IMPORT_JOB_NOT_FOUND"
	CodeInvalidImportCSV          = "INVALID_IMPORT_CSV"
	CodeImportRowLimitExceeded    = "IMPORT_ROW_LIMIT_EXCEEDED"
	CodeImportActiveLimitExceeded = "IMPORT_ACTIVE_LIMIT_EXCEEDED"
)

// ErrorCodes 返回 bulkimport 模块全部稳定错误码（固定升序，供 OpenAPI 契约测试校对）。
func ErrorCodes() []string {
	return []string{
		CodeImportActiveLimitExceeded,
		CodeImportJobNotFound,
		CodeImportRowLimitExceeded,
		CodeInvalidImportCSV,
	}
}

var (
	// ErrNotFound 表示导入任务不存在或属于其他租户，HTTP 层映射为 404。
	ErrNotFound = errors.New("import job not found")
	// ErrInvalidCSV 表示 CSV 编码、表头、格式或空数据不符合导入要求，HTTP 层映射为 400。
	ErrInvalidCSV = errors.New("invalid import csv")
	// ErrRowLimitExceeded 表示 CSV 数据行数超过 MaxImportRows（5000 行），HTTP 层映射为 400。
	ErrRowLimitExceeded = errors.New("import csv row limit exceeded")
	// ErrActiveLimitExceeded 表示租户当前未完成导入任务数量已达上限，HTTP 层映射为 429。
	ErrActiveLimitExceeded = errors.New("too many active import jobs")
	// ErrInvalidFilename 表示上传文件名含非法字节或超过长度上限。
	ErrInvalidFilename = errors.New("invalid import filename")
)

// Status 表示导入任务的生命周期状态。
type Status string

const (
	StatusPending   Status = "pending"
	StatusRunning   Status = "running"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
)

// Valid 报告 s 是否属于受支持的导入任务状态枚举。
func (s Status) Valid() bool {
	switch s {
	case StatusPending, StatusRunning, StatusCompleted, StatusFailed:
		return true
	default:
		return false
	}
}

// Terminal 报告 s 是否已进入不再迁移的终态（completed 或 failed）。
func (s Status) Terminal() bool {
	return s == StatusCompleted || s == StatusFailed
}

// ImportJob 描述一条持久化的租户 CSV 批量导入异步任务。
type ImportJob struct {
	ID               int64
	TenantID         int64
	CreatedBy        *int64
	ActorKind        string
	ActorID          *int64
	RequestID        string
	Filename         string
	Status           Status
	TotalRows        int
	ProcessedRows    int
	SucceededRows    int
	FailedRows       int
	LastProcessedRow int
	ErrorMessage     string
	CreatedAt        time.Time
	UpdatedAt        time.Time
	StartedAt        *time.Time
	FinishedAt       *time.Time
}

// ImportJobError 描述一次导入作业中的单行校验或落库失败明细。
type ImportJobError struct {
	ID           int64
	TenantID     int64
	ImportJobID  int64
	RowNumber    int
	RawURL       string
	RawTitle     string
	RawExpires   string
	RawTags      string
	ErrorCode    string
	ErrorMessage string
	CreatedAt    time.Time
}

// ListJobsOptions 指定租户导入任务历史列表的 Keyset 分页查询参数。
type ListJobsOptions struct {
	TenantID int64
	Limit    int
	CursorID int64
}

// ParsedRow 保存 CSV 解析出的一行原始输入及 1 基数据行号。
type ParsedRow struct {
	RowNumber  int
	RawURL     string
	RawTitle   string
	RawExpires string
	RawTags    string
}

// ValidatedRow 保存单行通过领域校验后待批量入库的参数。
type ValidatedRow struct {
	RowNumber  int
	URL        string
	Title      string
	ExpiresAt  *time.Time
	TagNames   []string
	RawURL     string
	RawTitle   string
	RawExpires string
	RawTags    string
}

// RowFailure 记录单行校验或分配配额/标签阶段失败的机器可读原因。
type RowFailure struct {
	RowNumber    int
	RawURL       string
	RawTitle     string
	RawExpires   string
	RawTags      string
	ErrorCode    string
	ErrorMessage string
}

// JobPayload 是 Outbox 任务队列（KindLinkBulkImport）中持久化的 JSON 载荷。
type JobPayload struct {
	ImportJobID int64 `json:"import_job_id"`
	TenantID    int64 `json:"tenant_id"`
}

// ChunkOutcome 记录 worker 单次 ProcessChunk 提交带来的增量状态与是否完成终态。
type ChunkOutcome struct {
	Processed    int
	Succeeded    int
	Failed       int
	Completed    bool
	Transitioned bool
}

// NormalizeFilename 清理路径分隔符与控制字符，空串回落到 import.csv，并检查 UTF-8 与 255 字节上限。
func NormalizeFilename(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", ErrInvalidFilename
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultImportFilename, nil
	}
	trimmed = strings.ReplaceAll(trimmed, "\\", "/")
	base := path.Base(trimmed)
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		switch r {
		case '/', '\\', ';', '"':
			return -1
		default:
			return r
		}
	}, strings.TrimSpace(base))
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return DefaultImportFilename, nil
	}
	if len(cleaned) > MaxFilenameBytes {
		return "", ErrInvalidFilename
	}
	return cleaned, nil
}

/*
ParseCSV 解析租户上传的 CSV 原始字节并分配稳定的 1 基数据行号：
  - 剥离 UTF-8 BOM 并拒绝非 UTF-8 字节流；
  - 要求首行为包含 url 的表头（大小写不敏感），支持 title、expires_at、tags 以及
    由 errors.csv 导出后经用户修改重新上传携带的 row_number、error_code、error_message 列；
  - 空文件、零数据行、重复/未知列、额外多出未加引号的列返回 ErrInvalidCSV，超过 5000 行返回 ErrRowLimitExceeded。
*/
func ParseCSV(raw []byte) ([]ParsedRow, error) {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("%w: empty csv payload", ErrInvalidCSV)
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("%w: csv must be valid UTF-8", ErrInvalidCSV)
	}

	reader := csv.NewReader(bytes.NewReader(raw))
	reader.FieldsPerRecord = -1

	headerRec, err := reader.Read()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: missing header row", ErrInvalidCSV)
		}
		return nil, fmt.Errorf("%w: parse header: %w", ErrInvalidCSV, err)
	}

	colIdx, err := parseCSVHeader(headerRec)
	if err != nil {
		return nil, err
	}

	rows := make([]ParsedRow, 0, 32)
	for {
		rec, readErr := reader.Read()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, fmt.Errorf("%w: line %d: %w", ErrInvalidCSV, len(rows)+2, readErr)
		}
		if len(rec) > len(headerRec) {
			return nil, fmt.Errorf("%w: row %d has too many columns", ErrInvalidCSV, len(rows)+1)
		}
		if len(rows) >= MaxImportRows {
			return nil, ErrRowLimitExceeded
		}
		rows = append(rows, ParsedRow{
			RowNumber:  len(rows) + 1,
			RawURL:     cellAt(rec, colIdx.url),
			RawTitle:   cellAt(rec, colIdx.title),
			RawExpires: cellAt(rec, colIdx.expiresAt),
			RawTags:    cellAt(rec, colIdx.tags),
		})
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%w: csv must contain at least one data row", ErrInvalidCSV)
	}
	return rows, nil
}

type csvColumnIndex struct {
	url       int
	title     int
	expiresAt int
	tags      int
}

func parseCSVHeader(header []string) (csvColumnIndex, error) {
	if len(header) == 0 {
		return csvColumnIndex{}, fmt.Errorf("%w: empty header row", ErrInvalidCSV)
	}
	idx := csvColumnIndex{
		url:       -1,
		title:     -1,
		expiresAt: -1,
		tags:      -1,
	}
	seen := make(map[string]struct{}, len(header))
	for i, rawName := range header {
		name := strings.ToLower(strings.TrimSpace(rawName))
		if name == "" {
			return csvColumnIndex{}, fmt.Errorf("%w: empty header column", ErrInvalidCSV)
		}
		if _, dup := seen[name]; dup {
			return csvColumnIndex{}, fmt.Errorf("%w: duplicate column %q", ErrInvalidCSV, name)
		}
		seen[name] = struct{}{}
		switch name {
		case "url":
			idx.url = i
		case "title":
			idx.title = i
		case "expires_at":
			idx.expiresAt = i
		case "tags":
			idx.tags = i
		case "row_number", "error_code", "error_message":
			// 兼容用户下载 errors.csv 修改坏行后直接重新导入的列头。
		default:
			return csvColumnIndex{}, fmt.Errorf("%w: unsupported column %q", ErrInvalidCSV, name)
		}
	}
	if idx.url < 0 {
		return csvColumnIndex{}, fmt.Errorf("%w: missing required url column", ErrInvalidCSV)
	}
	return idx, nil
}

func cellAt(rec []string, idx int) string {
	if idx < 0 || idx >= len(rec) {
		return ""
	}
	return rec[idx]
}

/*
ValidateRow 复用 link 域校验规则检查单行 CSV 数据：
  - url：http/https 绝对地址、非空、<= 2048 字节、无空白；
  - title：可选、UTF-8 <= 200 字节、无控制字符；
  - expires_at：可选 RFC3339 时间戳，且必须晚于当前时刻；
  - tags：分号 ; 分隔的可选标签名，逐一通过 ValidateTagName，大小写不敏感去重后不超过 MaxTagsPerLink（10 个）。
*/
func ValidateRow(row ParsedRow, now time.Time) (ValidatedRow, *RowFailure) {
	if now.IsZero() {
		now = time.Now()
	}
	nowUTC := now.UTC()

	validURL, err := link.ValidateURL(strings.TrimSpace(row.RawURL))
	if err != nil {
		return ValidatedRow{}, newRowFailure(row, "INVALID_URL", validationReason(err, "invalid url"))
	}

	validTitle, err := link.ValidateTitle(strings.TrimSpace(row.RawTitle))
	if err != nil {
		return ValidatedRow{}, newRowFailure(row, "INVALID_TITLE", validationReason(err, "invalid title"))
	}

	var validExpires *time.Time
	rawExpires := strings.TrimSpace(row.RawExpires)
	if rawExpires != "" {
		parsed, parseErr := time.Parse(time.RFC3339Nano, rawExpires)
		if parseErr != nil {
			return ValidatedRow{}, newRowFailure(row, "INVALID_EXPIRES_AT", "expires_at must be valid RFC3339 timestamp")
		}
		t := parsed.UTC()
		if !t.After(nowUTC) {
			return ValidatedRow{}, newRowFailure(row, "INVALID_EXPIRES_AT", "expires_at must be in the future")
		}
		validExpires = &t
	}

	var tagNames []string
	if rawTags := strings.TrimSpace(row.RawTags); rawTags != "" {
		parts := strings.Split(rawTags, ";")
		seenTags := make(map[string]struct{}, len(parts))
		tagNames = make([]string, 0, len(parts))
		for _, part := range parts {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			validName, tagErr := link.ValidateTagName(trimmed)
			if tagErr != nil {
				return ValidatedRow{}, newRowFailure(row, "INVALID_TAG_NAME", validationReason(tagErr, "invalid tag name"))
			}
			lowerName := strings.ToLower(validName)
			if _, dup := seenTags[lowerName]; dup {
				continue
			}
			seenTags[lowerName] = struct{}{}
			tagNames = append(tagNames, validName)
			if len(tagNames) > link.MaxTagsPerLink {
				return ValidatedRow{}, newRowFailure(row, "INVALID_TAG_IDS", fmt.Sprintf("cannot exceed %d tags per link", link.MaxTagsPerLink))
			}
		}
	}

	return ValidatedRow{
		RowNumber:  row.RowNumber,
		URL:        validURL,
		Title:      validTitle,
		ExpiresAt:  validExpires,
		TagNames:   tagNames,
		RawURL:     row.RawURL,
		RawTitle:   row.RawTitle,
		RawExpires: row.RawExpires,
		RawTags:    row.RawTags,
	}, nil
}

func validationReason(err error, fallback string) string {
	if verr, ok := errors.AsType[*link.ValidationError](err); ok && verr.Reason != "" {
		return verr.Field + ": " + verr.Reason
	}
	if err != nil {
		return err.Error()
	}
	return fallback
}

func newRowFailure(row ParsedRow, code, message string) *RowFailure {
	cleanCode := sanitizeDBText(code, maxErrorCodeLen)
	if cleanCode == "" {
		cleanCode = CodeInvalidImportCSV
	}
	cleanMsg := sanitizeDBText(message, maxErrorMsgLen)
	if cleanMsg == "" {
		cleanMsg = "invalid import row"
	}
	return &RowFailure{
		RowNumber:    row.RowNumber,
		RawURL:       sanitizeDBText(row.RawURL, maxStoredURLLen),
		RawTitle:     sanitizeDBText(row.RawTitle, maxStoredFieldLen),
		RawExpires:   sanitizeDBText(row.RawExpires, maxStoredFieldLen),
		RawTags:      sanitizeDBText(row.RawTags, maxStoredFieldLen),
		ErrorCode:    cleanCode,
		ErrorMessage: cleanMsg,
	}
}

func sanitizeDBText(s string, maxBytes int) string {
	if strings.ContainsRune(s, '\x00') {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	s = strings.ToValidUTF8(s, "")
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// cloneTagsSorted 返回不破坏入参的新增标签小写键去重列表，供数据库 IN/ANY 查询使用。
func collectUniqueLowerTags(rows []ValidatedRow) []string {
	if len(rows) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, 16)
	out := make([]string, 0, 16)
	for _, r := range rows {
		for _, name := range r.TagNames {
			low := strings.ToLower(name)
			if _, ok := seen[low]; !ok {
				seen[low] = struct{}{}
				out = append(out, low)
			}
		}
	}
	slices.Sort(out)
	return out
}
