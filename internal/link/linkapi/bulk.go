package linkapi

import (
	"log/slog"
	"net/http"

	"ori/internal/console"
	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

type bulkActionRequest struct {
	Action   string   `json:"action"`
	DomainID *int64   `json:"domain_id,omitempty"`
	Codes    []string `json:"codes"`
	TagIDs   []int64  `json:"tag_ids,omitempty"`
}

type bulkActionFailureResponse struct {
	Code      string `json:"code"`
	ErrorCode string `json:"error_code"`
	Message   string `json:"message"`
}

type bulkActionResponse struct {
	Action         string                      `json:"action"`
	Requested      int                         `json:"requested"`
	SucceededCount int                         `json:"succeeded_count"`
	FailedCount    int                         `json:"failed_count"`
	SucceededCodes []string                    `json:"succeeded_codes"`
	Failed         []bulkActionFailureResponse `json:"failed"`
}

/*
handleBulkAction 对最多 100 条短链执行批量状态切换、回收站清理或标签调整：
请求体整体验证失败（未知字段、非法 action、空/超长 codes、非法或越权 tag_ids）返回 400；
请求合法但部分短码不存在或被封禁时返回 200 OK 部分成功明细，便于前端展示可操作反馈与撤销入口。
*/
func (h *linkHandler) handleBulkAction(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "link.bulk")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req bulkActionRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		if console.IsJSONFieldError(err, "domain_id") {
			httpx.WriteAPIError(h.logger, r.Context(), w, console.InvalidFieldError(console.CodeInvalidDomainID, "invalid domain_id", "domain_id"))
			return
		}
		httpx.WriteAPIError(h.logger, r.Context(), w, console.InvalidRequestError(console.DecodeErrorMessage(err)))
		return
	}
	if req.DomainID != nil && *req.DomainID < 0 {
		httpx.WriteAPIError(h.logger, r.Context(), w, console.InvalidFieldError(console.CodeInvalidDomainID, "invalid domain_id", "domain_id"))
		return
	}
	logx.AddAttrs(r.Context(),
		slog.String("bulk_action", req.Action),
		slog.Int("total", len(req.Codes)),
	)

	res, err := h.admin.BulkAction(r.Context(), p.Tenant.ID, link.BulkActionRequest{
		Action:   link.BulkAction(req.Action),
		DomainID: req.DomainID,
		Codes:    req.Codes,
		TagIDs:   req.TagIDs,
	})
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "bulk link action", err, "bulk_action", req.Action)
		return
	}

	succeededCodes := make([]string, 0, len(res.Succeeded))
	for _, l := range res.Succeeded {
		succeededCodes = append(succeededCodes, l.Code)
	}
	failed := make([]bulkActionFailureResponse, 0, len(res.Failed))
	for _, f := range res.Failed {
		errCode := console.CodeInternalError
		msg := "internal error"
		if mapped, ok := console.MapDomainError(f.Err); ok {
			errCode = mapped.Code
			msg = mapped.Message
		}
		failed = append(failed, bulkActionFailureResponse{
			Code:      f.Code,
			ErrorCode: errCode,
			Message:   msg,
		})
	}

	logx.AddAttrs(r.Context(),
		slog.String("bulk_action", string(res.Action)),
		slog.Int("total", res.Requested),
		slog.Int("succeeded", len(succeededCodes)),
		slog.Int("failed", len(failed)),
	)
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, bulkActionResponse{
		Action:         string(res.Action),
		Requested:      res.Requested,
		SucceededCount: len(succeededCodes),
		FailedCount:    len(failed),
		SucceededCodes: succeededCodes,
		Failed:         failed,
	})
}
