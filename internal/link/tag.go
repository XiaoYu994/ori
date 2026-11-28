package link

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxTagNameBytes 限制单个标签名的 UTF-8 字节长度，与 tags.ck_tags_name 对齐。
	MaxTagNameBytes = 50
	// MaxTagsPerTenant 限制单个组织可创建的标签总数。
	MaxTagsPerTenant = 100
	// MaxTagsPerLink 限制单条短链最多绑定的标签数。
	MaxTagsPerLink = 10
	// MaxTagFilterIDs 限制列表查询一次传入的筛选标签 ID 数量。
	MaxTagFilterIDs = 10
)

var (
	// ErrTagNotFound 表示标签不存在或属于其他租户，HTTP 层映射为 404。
	ErrTagNotFound = errors.New("tag not found")
	// ErrTagConflict 表示同租户下存在大小写不敏感重名标签，HTTP 层映射为 409。
	ErrTagConflict = errors.New("tag name already exists")
	// ErrTagLimitExceeded 表示租户标签数达到 MaxTagsPerTenant 上限，HTTP 层映射为 403。
	ErrTagLimitExceeded = errors.New("tag limit exceeded")
	// ErrInvalidTagIDs 表示传入的 tag_ids 存在不存在或不属于当前租户的标签，HTTP 层映射为 400。
	ErrInvalidTagIDs = errors.New("one or more tags not found")
)

// TagColor 是受支持的标签配色枚举，与数据库 ck_tags_color 一一对应（ADR 0041）。
type TagColor string

const (
	TagColorSlate  TagColor = "slate"
	TagColorYellow TagColor = "yellow"
	TagColorMint   TagColor = "mint"
	TagColorPeach  TagColor = "peach"
	TagColorSky    TagColor = "sky"
	TagColorRose   TagColor = "rose"
	TagColorViolet TagColor = "violet"

	DefaultTagColor = TagColorSlate
)

// Valid 报告 c 是否属于受支持的标签颜色。
func (c TagColor) Valid() bool {
	switch c {
	case TagColorSlate, TagColorYellow, TagColorMint, TagColorPeach,
		TagColorSky, TagColorRose, TagColorViolet:
		return true
	default:
		return false
	}
}

// AllTagColors 返回所有受支持标签颜色的有序副本。
func AllTagColors() []TagColor {
	return []TagColor{
		TagColorSlate,
		TagColorYellow,
		TagColorMint,
		TagColorPeach,
		TagColorSky,
		TagColorRose,
		TagColorViolet,
	}
}

// TagMatchMode 控制列表多标签筛选时的匹配语义。
type TagMatchMode string

const (
	TagMatchAll TagMatchMode = "all"
	TagMatchAny TagMatchMode = "any"
)

// Valid 报告 m 是否属于受支持的多标签匹配模式。
func (m TagMatchMode) Valid() bool {
	switch m {
	case TagMatchAll, TagMatchAny:
		return true
	default:
		return false
	}
}

// TagSummary 是嵌在短链详情与列表项中的轻量标签视图。
type TagSummary struct {
	ID    int64
	Name  string
	Color TagColor
}

// Tag 是组织标签完整领域对象，LinkCount 仅统计未移入回收站的活跃关联短链数。
type Tag struct {
	ID        int64
	TenantID  int64
	Name      string
	Color     TagColor
	LinkCount int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// TagUpdate 描述 PATCH /api/v1/tags/{id} 要修改的字段。
type TagUpdate struct {
	Name  *string
	Color *TagColor
}

// Empty 报告 TagUpdate 是否没有任何需要更新的字段。
func (u TagUpdate) Empty() bool {
	return u.Name == nil && u.Color == nil
}

// ValidateTagName 规范化并校验标签名称（去首尾空白、禁止控制字符、1..50 UTF-8 字节）。
func ValidateTagName(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", &ValidationError{Field: "name", Reason: "must be valid UTF-8"}
	}
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", &ValidationError{Field: "name", Reason: "must not be empty"}
	}
	if len(name) > MaxTagNameBytes {
		return "", &ValidationError{Field: "name", Reason: fmt.Sprintf("longer than %d bytes", MaxTagNameBytes)}
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return "", &ValidationError{Field: "name", Reason: "must not contain control characters"}
	}
	return name, nil
}

// ValidateTagColor 校验标签颜色；空串回落为 DefaultTagColor。
func ValidateTagColor(raw string) (TagColor, error) {
	if raw == "" {
		return DefaultTagColor, nil
	}
	c := TagColor(raw)
	if !c.Valid() {
		return "", &ValidationError{Field: "color", Reason: "unsupported tag color"}
	}
	return c, nil
}

/*
NormalizeTagIDs 校验正整数标签 ID、去重并按升序排列。
升序归一化一方面让缓存/日志顺序稳定，另一方面让数据库对 tags 行加 FOR SHARE 锁时始终保持全局一致锁序，避免死锁。
*/
func NormalizeTagIDs(ids []int64, maxCount int) ([]int64, error) {
	if ids == nil {
		return nil, nil
	}
	if len(ids) == 0 {
		return []int64{}, nil
	}
	if maxCount > 0 && len(ids) > maxCount*4 {
		return nil, &ValidationError{Field: "tag_ids", Reason: fmt.Sprintf("cannot exceed %d items", maxCount)}
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, &ValidationError{Field: "tag_ids", Reason: "must contain positive integers"}
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if maxCount > 0 && len(out) > maxCount {
		return nil, &ValidationError{Field: "tag_ids", Reason: fmt.Sprintf("cannot exceed %d items", maxCount)}
	}
	slices.Sort(out)
	return out, nil
}
