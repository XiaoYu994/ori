package console

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"shortlink/internal/httpx"
	"shortlink/internal/identity"
	"shortlink/internal/link"
)

/*
updateLinkRequest 用 RawMessage 保留「字段没传」和「传了 null」的区别。
*time.Time、*bool 区分不了这两种情况；语义由 ADR 0011、ADR 0016 定，
解析放在 decodeUpdateRequest。
*/
type updateLinkRequest struct {
	URL             json.RawMessage `json:"url"`
	Title           json.RawMessage `json:"title"`
	ExpiresAt       json.RawMessage `json:"expires_at"`
	Disabled        json.RawMessage `json:"disabled"`
	TagIDs          json.RawMessage `json:"tag_ids"`
	ExpectedVersion json.RawMessage `json:"expected_version"`
}

/*
handleUpdate 修改 url、title、expires_at 和/或停用状态（可附带 optimistic lock expected_version）。
具备 links:read 时返回 200（带 ETag）和修改后的链接；只有 links:write 时返回 204。
不能改 code、tenant_id、created_at、clicks、clicks_today；
未知字段、空对象和非法值返回 400；版本冲突返回 409；被封禁的链接返回 403。
*/
func (s *Server) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(s.logger, r) {
		return
	}
	p, ok := principalOrInternalError(s.logger, w, r)
	if !ok {
		return
	}
	code, ok := s.validLinkCode(w, r)
	if !ok {
		return
	}

	body, ok := readSmallRequestBody(s.logger, w, r)
	if !ok {
		return
	}
	update, err := decodeUpdateRequest(body)
	if err != nil {
		s.writeDecodeError(w, r, err)
		return
	}

	updated, err := s.admin.Update(r.Context(), p.Tenant.ID, code, update)
	if err != nil {
		s.handleAdminStoreError(w, r, "update link", err, code)
		return
	}
	/*
		链接对象属于 links:read。只校验写权限的 PATCH 若把整行返回，
		没有读权限的密钥也能看到目标地址和点击数。
	*/
	if s.authz != nil && s.authz.Can(p, identity.PermLinksRead) {
		w.Header().Set("ETag", formatLinkETag(updated.Version))
		httpx.WriteJSON(s.logger, r.Context(), w, http.StatusOK, newLinkResponse(*updated, s.hasModule(ModuleAnalytics)))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

/*
decodeUpdateRequest 解析 PATCH 语义：
  - url 出现时必须按创建规则校验；
  - title 出现时必须是字符串（允许空串清空，禁止 null）；
  - expires_at 出现且为字符串时必须是将来时间，为 null 时清除过期时间；
  - disabled 出现时必须是布尔值：true 停用，false 启用；
  - expected_version 可选，出现时必须是正整数；
  - 未修改任何字段、空对象和未知字段都返回 400。
*/
func decodeUpdateRequest(body []byte) (link.Update, error) {
	var req updateLinkRequest
	if err := decodeStrict(body, &req); err != nil {
		return link.Update{}, err
	}

	var update link.Update
	if req.URL != nil {
		var raw string
		if err := json.Unmarshal(req.URL, &raw); err != nil {
			return link.Update{}, badRequestError("invalid url")
		}
		valid, err := link.ValidateURL(raw)
		if err != nil {
			return link.Update{}, err
		}
		update.URL = &valid
	}

	if req.Title != nil {
		if string(bytes.TrimSpace(req.Title)) == "null" {
			return link.Update{}, badRequestError("invalid title")
		}
		var raw string
		if err := json.Unmarshal(req.Title, &raw); err != nil {
			return link.Update{}, badRequestError("invalid title")
		}
		valid, err := link.ValidateTitle(raw)
		if err != nil {
			return link.Update{}, err
		}
		update.Title = &valid
	}

	if req.ExpiresAt != nil {
		if string(bytes.TrimSpace(req.ExpiresAt)) == "null" {
			update.ClearExpiresAt = true
		} else {
			var raw string
			if err := json.Unmarshal(req.ExpiresAt, &raw); err != nil {
				return link.Update{}, badRequestError("invalid expires_at")
			}
			at, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return link.Update{}, badRequestError("invalid expires_at")
			}
			expires, err := link.ValidateExpiresAt(&at)
			if err != nil {
				return link.Update{}, err
			}
			update.ExpiresAt = expires
		}
	}

	if req.Disabled != nil {
		// encoding/json 把 null 解进 bool 时返回 nil 并保持零值，必须显式区分。
		if string(bytes.TrimSpace(req.Disabled)) == "null" {
			return link.Update{}, badRequestError("invalid disabled")
		}
		var raw bool
		if err := json.Unmarshal(req.Disabled, &raw); err != nil {
			return link.Update{}, badRequestError("invalid disabled")
		}
		update.Disabled = &raw
	}

	if req.TagIDs != nil {
		if string(bytes.TrimSpace(req.TagIDs)) == "null" {
			return link.Update{}, badRequestError("invalid tag_ids")
		}
		var raw []int64
		if err := json.Unmarshal(req.TagIDs, &raw); err != nil {
			return link.Update{}, badRequestError("invalid tag_ids")
		}
		norm, err := link.NormalizeTagIDs(raw, link.MaxTagsPerLink)
		if err != nil {
			return link.Update{}, err
		}
		if norm == nil {
			norm = []int64{}
		}
		update.TagIDs = &norm
	}

	if req.ExpectedVersion != nil {
		if string(bytes.TrimSpace(req.ExpectedVersion)) == "null" {
			return link.Update{}, badRequestError("invalid expected_version")
		}
		var ver int
		if err := json.Unmarshal(req.ExpectedVersion, &ver); err != nil || ver <= 0 {
			return link.Update{}, badRequestError("invalid expected_version")
		}
		update.ExpectedVersion = &ver
	}

	if update.Empty() {
		return link.Update{}, badRequestError("at least one of url, title, expires_at, disabled or tag_ids is required")
	}
	return update, nil
}

// writeDecodeError 把字段校验、语义错误和 JSON 语法错误分别映射成客户端短句。
func (s *Server) writeDecodeError(w http.ResponseWriter, r *http.Request, err error) {
	if verr, ok := errors.AsType[*link.ValidationError](err); ok {
		httpx.WriteError(s.logger, r.Context(), w, http.StatusBadRequest, verr.Error())
		return
	}
	if bad, ok := errors.AsType[badRequestError](err); ok {
		httpx.WriteError(s.logger, r.Context(), w, http.StatusBadRequest, string(bad))
		return
	}
	httpx.WriteError(s.logger, r.Context(), w, http.StatusBadRequest, decodeErrorMessage(err))
}
