package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"shortlink/internal/httpx"
	"shortlink/internal/link"
)

// TagStore 定义短链标签管理 HTTP 接口所需的存储能力，由 postgres.Store 实现（ADR 0041）。
type TagStore interface {
	ListTags(ctx context.Context, tenantID int64) ([]link.Tag, error)
	CreateTag(ctx context.Context, tenantID int64, name string, color link.TagColor) (*link.Tag, error)
	UpdateTag(ctx context.Context, tenantID, tagID int64, u link.TagUpdate) (*link.Tag, error)
	DeleteTag(ctx context.Context, tenantID, tagID int64) error
}

type tagHandler struct {
	logger *slog.Logger
	tags   TagStore
}

func newTagHandler(logger *slog.Logger, tags TagStore) *tagHandler {
	return &tagHandler{
		logger: logger,
		tags:   tags,
	}
}

type tagResponse struct {
	ID        int64         `json:"id"`
	Name      string        `json:"name"`
	Color     link.TagColor `json:"color"`
	LinkCount int64         `json:"link_count"`
	CreatedAt time.Time     `json:"created_at"`
	UpdatedAt time.Time     `json:"updated_at"`
}

type listTagsResponse struct {
	Items []tagResponse `json:"items"`
}

type createTagRequest struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

type updateTagRequest struct {
	Name  json.RawMessage `json:"name"`
	Color json.RawMessage `json:"color"`
}

func newTagResponse(t link.Tag) tagResponse {
	return tagResponse{
		ID:        t.ID,
		Name:      t.Name,
		Color:     t.Color,
		LinkCount: t.LinkCount,
		CreatedAt: t.CreatedAt,
		UpdatedAt: t.UpdatedAt,
	}
}

func (h *tagHandler) handleList(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	p, ok := principalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	items, err := h.tags.ListTags(r.Context(), p.Tenant.ID)
	if err != nil {
		h.handleTagError(w, r, "list tags", err)
		return
	}
	resp := listTagsResponse{Items: make([]tagResponse, 0, len(items))}
	for _, item := range items {
		resp.Items = append(resp.Items, newTagResponse(item))
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

func (h *tagHandler) handleCreate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	p, ok := principalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	body, ok := readSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req createTagRequest
	if err := decodeStrict(body, &req); err != nil {
		if isJSONFieldError(err, "name") {
			httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, "invalid name")
			return
		}
		if isJSONFieldError(err, "color") {
			httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, "invalid color")
			return
		}
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, decodeErrorMessage(err))
		return
	}

	name, err := link.ValidateTagName(req.Name)
	if err != nil {
		h.handleTagError(w, r, "validate tag name", err)
		return
	}
	color, err := link.ValidateTagColor(req.Color)
	if err != nil {
		h.handleTagError(w, r, "validate tag color", err)
		return
	}

	created, err := h.tags.CreateTag(r.Context(), p.Tenant.ID, name, color)
	if err != nil {
		h.handleTagError(w, r, "create tag", err)
		return
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusCreated, newTagResponse(*created))
}

func (h *tagHandler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	p, ok := principalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	tagID, ok := parsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, "invalid tag id")
		return
	}
	body, ok := readSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	u, err := decodeUpdateTagRequest(body)
	if err != nil {
		if verr, ok := errors.AsType[*link.ValidationError](err); ok {
			httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, verr.Error())
			return
		}
		if bad, ok := errors.AsType[badRequestError](err); ok {
			httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, string(bad))
			return
		}
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, decodeErrorMessage(err))
		return
	}

	updated, err := h.tags.UpdateTag(r.Context(), p.Tenant.ID, tagID, u)
	if err != nil {
		h.handleTagError(w, r, "update tag", err)
		return
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, newTagResponse(*updated))
}

func (h *tagHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	p, ok := principalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	tagID, ok := parsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, "invalid tag id")
		return
	}
	if err := h.tags.DeleteTag(r.Context(), p.Tenant.ID, tagID); err != nil {
		h.handleTagError(w, r, "delete tag", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func decodeUpdateTagRequest(body []byte) (link.TagUpdate, error) {
	var req updateTagRequest
	if err := decodeStrict(body, &req); err != nil {
		return link.TagUpdate{}, err
	}
	var out link.TagUpdate
	if req.Name != nil {
		if string(bytes.TrimSpace(req.Name)) == "null" {
			return link.TagUpdate{}, badRequestError("invalid name")
		}
		var raw string
		if err := json.Unmarshal(req.Name, &raw); err != nil {
			return link.TagUpdate{}, badRequestError("invalid name")
		}
		valid, err := link.ValidateTagName(raw)
		if err != nil {
			return link.TagUpdate{}, err
		}
		out.Name = &valid
	}
	if req.Color != nil {
		if string(bytes.TrimSpace(req.Color)) == "null" {
			return link.TagUpdate{}, badRequestError("invalid color")
		}
		var raw string
		if err := json.Unmarshal(req.Color, &raw); err != nil || raw == "" {
			return link.TagUpdate{}, badRequestError("invalid color")
		}
		valid, err := link.ValidateTagColor(raw)
		if err != nil {
			return link.TagUpdate{}, err
		}
		out.Color = &valid
	}
	if out.Empty() {
		return link.TagUpdate{}, badRequestError("at least one of name or color is required")
	}
	return out, nil
}

func (h *tagHandler) handleTagError(w http.ResponseWriter, r *http.Request, op string, err error) {
	switch {
	case errors.Is(err, link.ErrTagNotFound):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusNotFound, link.ErrTagNotFound.Error())
	case errors.Is(err, link.ErrTagConflict):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusConflict, link.ErrTagConflict.Error())
	case errors.Is(err, link.ErrTagLimitExceeded):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusForbidden, link.ErrTagLimitExceeded.Error())
	default:
		if verr, ok := errors.AsType[*link.ValidationError](err); ok {
			httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, verr.Error())
			return
		}
		httpx.HandleStoreError(h.logger, w, r, op, err)
	}
}
