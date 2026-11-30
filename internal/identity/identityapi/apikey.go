package identityapi

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

// APIKeyStore 定义组织内自助管理 API Key 所需的存储能力（3 个方法），由 postgres.Store 实现。
type APIKeyStore interface {
	ListOrgAPIKeys(ctx context.Context, tenantID int64) ([]identity.APIKeyInfo, error)
	IssueOrgAPIKey(ctx context.Context, p identity.IssueOrgAPIKeyParams) (identity.IssuedOrgAPIKey, error)
	RevokeOrgAPIKey(ctx context.Context, tenantID, actorUserID, keyID int64) error
}

/*
apiKeyHandler 独立承接 /api/v1/api-keys 的列表、签发与吊销。
仅允许拥有 apikeys:read / apikeys:write 的会话用户（owner、admin）调用；
handler 内做 ActorUser 纵深防御，杜绝 API Key 签发或吊销其他 API Key。
*/
type apiKeyHandler struct {
	logger  *slog.Logger
	apiKeys APIKeyStore
}

func newAPIKeyHandler(logger *slog.Logger, apiKeys APIKeyStore) *apiKeyHandler {
	return &apiKeyHandler{
		logger:  logger,
		apiKeys: apiKeys,
	}
}

type apiKeyResponse struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name,omitempty"`
	Scopes     []string   `json:"scopes"`
	Status     string     `json:"status"`
	CreatedBy  *int64     `json:"created_by,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

type listAPIKeysResponse struct {
	Items []apiKeyResponse `json:"items"`
}

type issueAPIKeyRequest struct {
	Name      string     `json:"name,omitempty"`
	Scopes    []string   `json:"scopes"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type issueAPIKeyResponse struct {
	apiKeyResponse
	APIKey string `json:"api_key"`
}

func newAPIKeyResponse(k identity.APIKeyInfo, now time.Time) apiKeyResponse {
	scopes := make([]string, len(k.Scopes))
	for i, s := range k.Scopes {
		scopes[i] = string(s)
	}
	return apiKeyResponse{
		ID:         k.ID,
		Name:       k.Name,
		Scopes:     scopes,
		Status:     k.Status(now),
		CreatedBy:  k.CreatedBy,
		CreatedAt:  k.CreatedAt.UTC(),
		LastUsedAt: k.LastUsedAt,
		ExpiresAt:  k.ExpiresAt,
		RevokedAt:  k.RevokedAt,
	}
}

func (h *apiKeyHandler) handleList(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "api_key.list")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	keys, err := h.apiKeys.ListOrgAPIKeys(r.Context(), p.Tenant.ID)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "list api keys", err)
		return
	}
	logx.AddAttrs(r.Context(), slog.Int("rows", len(keys)))
	now := time.Now().UTC()
	resp := listAPIKeysResponse{Items: make([]apiKeyResponse, 0, len(keys))}
	for _, k := range keys {
		resp.Items = append(resp.Items, newAPIKeyResponse(k, now))
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

func (h *apiKeyHandler) handleIssue(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "api_key.issue")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req issueAPIKeyRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		httpx.WriteAPIError(h.logger, r.Context(), w, console.DecodeExpiresAtError(err))
		return
	}

	keyName, err := identity.NormalizeAPIKeyName(req.Name)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "validate api key name", err)
		return
	}

	rawScopes := make([]identity.Perm, len(req.Scopes))
	for i, s := range req.Scopes {
		rawScopes[i] = identity.Perm(s)
	}
	scopes, err := identity.NormalizeAPIKeyScopes(rawScopes)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "validate api key scopes", err)
		return
	}
	logx.AddAttrs(r.Context(), slog.Int("scopes_count", len(scopes)))

	issued, err := h.apiKeys.IssueOrgAPIKey(r.Context(), identity.IssueOrgAPIKeyParams{
		TenantID:  p.Tenant.ID,
		CreatedBy: p.ActorID,
		Name:      keyName,
		Scopes:    scopes,
		ExpiresAt: req.ExpiresAt,
	})
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "issue api key", err)
		return
	}
	logx.SetResource(r.Context(), "api_key", strconv.FormatInt(issued.Key.ID, 10))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusCreated, issueAPIKeyResponse{
		apiKeyResponse: newAPIKeyResponse(issued.Key, time.Now().UTC()),
		APIKey:         issued.Plaintext,
	})
}

func (h *apiKeyHandler) handleRevoke(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "api_key.revoke")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	keyID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid api key id")
		return
	}
	logx.SetResource(r.Context(), "api_key", strconv.FormatInt(keyID, 10))
	if err := h.apiKeys.RevokeOrgAPIKey(r.Context(), p.Tenant.ID, p.ActorID, keyID); err != nil {
		console.WriteMappedError(h.logger, w, r, "revoke api key", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
