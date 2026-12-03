package linkapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

/*
updateLinkRequest 用 RawMessage 保留「字段没传」和「传了 null」的区别。
*time.Time、*bool 区分不了这两种情况；PATCH 三态与封禁只读语义见 docs/domains/links.md，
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
func (h *linkHandler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "link.update")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	code, ok := validLinkCode(h.logger, w, r)
	if !ok {
		return
	}
	domainID, err := parseOptionalDomainID(r.URL.Query().Get("domain_id"))
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "parse domain_id", err)
		return
	}
	logx.SetResource(r.Context(), "link", code)

	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	update, err := decodeUpdateRequest(body)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "decode update link", err)
		return
	}
	if update.URL != nil {
		logx.AddAttrs(r.Context(), slog.String("dest_host", logx.URLHost(*update.URL)))
	}
	if update.Disabled != nil {
		logx.AddAttrs(r.Context(), slog.Bool("disabled", *update.Disabled))
	}

	updated, err := h.admin.Update(r.Context(), p.Tenant.ID, code, domainID, update)
	if err != nil {
		h.handleAdminStoreError(w, r, "update link", err, code)
		return
	}
	/*
		链接对象属于 links:read。只校验写权限的 PATCH 若把整行返回，
		没有读权限的密钥也能看到目标地址和点击数。
	*/
	if h.authz != nil && h.authz.Can(p, identity.PermLinksRead) {
		w.Header().Set("ETag", formatLinkETag(updated.Version))
		httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, newLinkResponse(*updated, h.analyticsEnabled))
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
	if err := console.DecodeStrict(body, &req); err != nil {
		return link.Update{}, console.InvalidRequestError(console.DecodeErrorMessage(err))
	}

	var update link.Update
	if req.URL != nil {
		var raw string
		if err := json.Unmarshal(req.URL, &raw); err != nil {
			return link.Update{}, console.InvalidFieldError(console.CodeInvalidURL, "invalid url", "url")
		}
		valid, err := link.ValidateURL(raw)
		if err != nil {
			return link.Update{}, err
		}
		update.URL = &valid
	}

	if req.Title != nil {
		if string(bytes.TrimSpace(req.Title)) == "null" {
			return link.Update{}, console.InvalidFieldError(console.CodeInvalidTitle, "invalid title", "title")
		}
		var raw string
		if err := json.Unmarshal(req.Title, &raw); err != nil {
			return link.Update{}, console.InvalidFieldError(console.CodeInvalidTitle, "invalid title", "title")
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
				return link.Update{}, console.InvalidFieldError(console.CodeInvalidExpiresAt, "invalid expires_at", "expires_at")
			}
			at, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return link.Update{}, console.InvalidFieldError(console.CodeInvalidExpiresAt, "invalid expires_at", "expires_at")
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
			return link.Update{}, console.InvalidFieldError(console.CodeInvalidRequest, "invalid disabled", "disabled")
		}
		var raw bool
		if err := json.Unmarshal(req.Disabled, &raw); err != nil {
			return link.Update{}, console.InvalidFieldError(console.CodeInvalidRequest, "invalid disabled", "disabled")
		}
		update.Disabled = &raw
	}

	if req.TagIDs != nil {
		if string(bytes.TrimSpace(req.TagIDs)) == "null" {
			return link.Update{}, console.InvalidFieldError(console.CodeInvalidTagIDs, "invalid tag_ids", "tag_ids")
		}
		var raw []int64
		if err := json.Unmarshal(req.TagIDs, &raw); err != nil {
			return link.Update{}, console.InvalidFieldError(console.CodeInvalidTagIDs, "invalid tag_ids", "tag_ids")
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
			return link.Update{}, console.InvalidFieldError(console.CodeInvalidExpectedVersion, "invalid expected_version", "expected_version")
		}
		var ver int
		if err := json.Unmarshal(req.ExpectedVersion, &ver); err != nil || ver <= 0 {
			return link.Update{}, console.InvalidFieldError(console.CodeInvalidExpectedVersion, "invalid expected_version", "expected_version")
		}
		update.ExpectedVersion = &ver
	}

	if update.Empty() {
		return link.Update{}, console.InvalidRequestError("at least one of url, title, expires_at, disabled or tag_ids is required")
	}
	return update, nil
}
