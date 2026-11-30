package linkapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"ori/internal/console"
	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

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
	logx.SetAction(r.Context(), "tag.list")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	items, err := h.tags.ListTags(r.Context(), p.Tenant.ID)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "list tags", err)
		return
	}
	resp := listTagsResponse{Items: make([]tagResponse, 0, len(items))}
	for _, item := range items {
		resp.Items = append(resp.Items, newTagResponse(item))
	}
	logx.AddAttrs(r.Context(), slog.Int("rows", len(resp.Items)))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

func (h *tagHandler) handleCreate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "tag.create")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req createTagRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		var apiErr *httpx.APIError
		switch {
		case console.IsJSONFieldError(err, "name"):
			apiErr = console.InvalidFieldError(console.CodeInvalidTagName, "invalid name", "name")
		case console.IsJSONFieldError(err, "color"):
			apiErr = console.InvalidFieldError(console.CodeInvalidTagColor, "invalid color", "color")
		default:
			apiErr = console.InvalidRequestError(console.DecodeErrorMessage(err))
		}
		httpx.WriteAPIError(h.logger, r.Context(), w, apiErr)
		return
	}

	name, err := link.ValidateTagName(req.Name)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "validate tag name", err)
		return
	}
	color, err := link.ValidateTagColor(req.Color)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "validate tag color", err)
		return
	}

	created, err := h.tags.CreateTag(r.Context(), p.Tenant.ID, name, color)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "create tag", err)
		return
	}
	logx.SetResource(r.Context(), "tag", strconv.FormatInt(created.ID, 10))
	logx.AddAttrs(r.Context(), slog.String("tag_name", created.Name))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusCreated, newTagResponse(*created))
}

func (h *tagHandler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "tag.update")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	tagID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid tag id")
		return
	}
	logx.SetResource(r.Context(), "tag", strconv.FormatInt(tagID, 10))
	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	u, err := decodeUpdateTagRequest(body)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "decode update tag", err)
		return
	}

	updated, err := h.tags.UpdateTag(r.Context(), p.Tenant.ID, tagID, u)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "update tag", err)
		return
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, newTagResponse(*updated))
}

func (h *tagHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "tag.delete")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	tagID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid tag id")
		return
	}
	logx.SetResource(r.Context(), "tag", strconv.FormatInt(tagID, 10))
	if err := h.tags.DeleteTag(r.Context(), p.Tenant.ID, tagID); err != nil {
		console.WriteMappedError(h.logger, w, r, "delete tag", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func decodeUpdateTagRequest(body []byte) (link.TagUpdate, error) {
	var req updateTagRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		return link.TagUpdate{}, console.InvalidRequestError(console.DecodeErrorMessage(err))
	}
	var out link.TagUpdate
	if req.Name != nil {
		if string(bytes.TrimSpace(req.Name)) == "null" {
			return link.TagUpdate{}, console.InvalidFieldError(console.CodeInvalidTagName, "invalid name", "name")
		}
		var raw string
		if err := json.Unmarshal(req.Name, &raw); err != nil {
			return link.TagUpdate{}, console.InvalidFieldError(console.CodeInvalidTagName, "invalid name", "name")
		}
		valid, err := link.ValidateTagName(raw)
		if err != nil {
			return link.TagUpdate{}, err
		}
		out.Name = &valid
	}
	if req.Color != nil {
		if string(bytes.TrimSpace(req.Color)) == "null" {
			return link.TagUpdate{}, console.InvalidFieldError(console.CodeInvalidTagColor, "invalid color", "color")
		}
		var raw string
		if err := json.Unmarshal(req.Color, &raw); err != nil || raw == "" {
			return link.TagUpdate{}, console.InvalidFieldError(console.CodeInvalidTagColor, "invalid color", "color")
		}
		valid, err := link.ValidateTagColor(raw)
		if err != nil {
			return link.TagUpdate{}, err
		}
		out.Color = &valid
	}
	if out.Empty() {
		return link.TagUpdate{}, console.InvalidRequestError("at least one of name or color is required")
	}
	return out, nil
}
