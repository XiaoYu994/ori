package link

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxBulkActionCodes 限制单次批量短链操作允许传入的去重短码上限。
const MaxBulkActionCodes = 100

// BulkAction 表示管理台支持的短链批量操作动作枚举。
type BulkAction string

const (
	BulkActionEnable          BulkAction = "enable"
	BulkActionDisable         BulkAction = "disable"
	BulkActionDelete          BulkAction = "delete"
	BulkActionRestore         BulkAction = "restore"
	BulkActionPermanentDelete BulkAction = "permanent_delete"
	BulkActionAddTags         BulkAction = "add_tags"
	BulkActionRemoveTags      BulkAction = "remove_tags"
)

// Valid 报告 a 是否属于受支持的批量操作枚举。
func (a BulkAction) Valid() bool {
	switch a {
	case BulkActionEnable,
		BulkActionDisable,
		BulkActionDelete,
		BulkActionRestore,
		BulkActionPermanentDelete,
		BulkActionAddTags,
		BulkActionRemoveTags:
		return true
	default:
		return false
	}
}

// NeedsTags 报告该批量动作是否必须携带非空 tag_ids。
func (a BulkAction) NeedsTags() bool {
	return a == BulkActionAddTags || a == BulkActionRemoveTags
}

// BulkActionRequest 描述对一组短码执行的批量动作参数。
type BulkActionRequest struct {
	Action   BulkAction
	DomainID *int64
	Codes    []string
	TagIDs   []int64
}

// BulkActionFailure 记录批量动作中单条失败短码与对应领域错误。
type BulkActionFailure struct {
	Code string
	Err  error
}

// BulkActionResult 汇总批量操作的部分成功与失败结果。
type BulkActionResult struct {
	Action    BulkAction
	Requested int
	Succeeded []Link
	Failed    []BulkActionFailure
}

// NormalizeBulkRequest 校验批量动作、去重短码与标签 ID，返回规范化后的唯一短码与升序标签切片。
func NormalizeBulkRequest(req BulkActionRequest) (codes []string, tagIDs []int64, err error) {
	if !req.Action.Valid() {
		return nil, nil, &ValidationError{Field: "action", Reason: "unsupported bulk action"}
	}
	if len(req.Codes) == 0 {
		return nil, nil, &ValidationError{Field: "codes", Reason: "must not be empty"}
	}
	if len(req.Codes) > MaxBulkActionCodes*4 {
		return nil, nil, &ValidationError{Field: "codes", Reason: fmt.Sprintf("cannot exceed %d items", MaxBulkActionCodes)}
	}

	seen := make(map[string]struct{}, len(req.Codes))
	codes = make([]string, 0, len(req.Codes))
	for _, raw := range req.Codes {
		if !utf8.ValidString(raw) {
			return nil, nil, &ValidationError{Field: "codes", Reason: "contains invalid code"}
		}
		code := strings.TrimSpace(raw)
		if code == "" || len(code) > 64 || strings.ContainsFunc(code, unicode.IsControl) {
			return nil, nil, &ValidationError{Field: "codes", Reason: "contains invalid code"}
		}
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		codes = append(codes, code)
	}
	if len(codes) == 0 {
		return nil, nil, &ValidationError{Field: "codes", Reason: "must not be empty"}
	}
	if len(codes) > MaxBulkActionCodes {
		return nil, nil, &ValidationError{Field: "codes", Reason: fmt.Sprintf("cannot exceed %d items", MaxBulkActionCodes)}
	}

	if req.Action.NeedsTags() {
		normTags, tagErr := NormalizeTagIDs(req.TagIDs, MaxTagsPerLink)
		if tagErr != nil {
			return nil, nil, tagErr
		}
		if len(normTags) == 0 {
			return nil, nil, &ValidationError{Field: "tag_ids", Reason: "must not be empty"}
		}
		tagIDs = normTags
	} else if len(req.TagIDs) > 0 {
		return nil, nil, &ValidationError{Field: "tag_ids", Reason: "must be empty for this action"}
	}
	return codes, tagIDs, nil
}
