package console

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"shortlink/internal/click"
	"shortlink/internal/httpx"
	"shortlink/internal/identity"
)

const accountSettingsPath = "/settings/account"

/*
AccountStore 定义个人账号资料、已绑定登录身份与活跃多设备会话治理所需的存储能力（ADR 0039）。
接口定义在使用方，生产由 postgres.Store 实现。
*/
type AccountStore interface {
	UpdateUserProfile(ctx context.Context, userID int64, name string) (identity.User, error)
	ListUserIdentities(ctx context.Context, userID int64) ([]identity.UserIdentity, error)
	UnlinkUserIdentity(ctx context.Context, userID, identityID int64) (identity.UserIdentity, error)
	ListUserSessions(ctx context.Context, userID int64) ([]identity.ActiveSession, error)
	RevokeUserSession(ctx context.Context, userID, sessionID int64) error
	RevokeOtherUserSessions(ctx context.Context, userID, currentSessionID int64) (int64, error)
}

/*
accountHandler 承接纯用户级账号治理 API（/api/v1/account/*），
不依赖 X-Org-ID 也不受组织 RBAC 限制，仅认唯一 sl_session 会话 Cookie（ADR 0039）。
*/
type accountHandler struct {
	logger *slog.Logger
	store  AccountStore
}

func newAccountHandler(logger *slog.Logger, store AccountStore) *accountHandler {
	return &accountHandler{
		logger: logger,
		store:  store,
	}
}

type updateAccountProfileRequest struct {
	Name string `json:"name"`
}

type updateAccountProfileResponse struct {
	User loginUserResponse `json:"user"`
}

type accountIdentityResponse struct {
	ID            int64     `json:"id"`
	Provider      string    `json:"provider"`
	Issuer        string    `json:"issuer"`
	Label         string    `json:"label"`
	Email         string    `json:"email"`
	EmailVerified bool      `json:"email_verified"`
	CreatedAt     time.Time `json:"created_at"`
}

type listAccountIdentitiesResponse struct {
	Items []accountIdentityResponse `json:"items"`
}

type accountSessionResponse struct {
	ID         int64     `json:"id"`
	Device     string    `json:"device"`
	OS         string    `json:"os"`
	Browser    string    `json:"browser"`
	LastIP     string    `json:"last_ip"`
	Current    bool      `json:"current"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type listAccountSessionsResponse struct {
	Items []accountSessionResponse `json:"items"`
}

type revokeOtherSessionsResponse struct {
	RevokedCount int64 `json:"revoked_count"`
}

func (h *accountHandler) handleUpdateProfile(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	info, ok := sessionInfoOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	body, ok := readSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req updateAccountProfileRequest
	if err := decodeStrict(body, &req); err != nil {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, profileDecodeMessage(err))
		return
	}

	updated, err := h.store.UpdateUserProfile(r.Context(), info.User.ID, req.Name)
	if err != nil {
		h.handleAccountStoreError(w, r, "update account profile", err)
		return
	}

	logAccountSecurityEvent(h.logger, r, slog.LevelInfo, "account.profile_updated", info.User.ID, info.SessionID)
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, updateAccountProfileResponse{
		User: loginUserResponse{
			ID:    updated.ID,
			Email: updated.Email,
			Name:  updated.Name,
		},
	})
}

func (h *accountHandler) handleListIdentities(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	info, ok := sessionInfoOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	items, err := h.store.ListUserIdentities(r.Context(), info.User.ID)
	if err != nil {
		httpx.HandleStoreError(h.logger, w, r, "list user identities", err)
		return
	}

	resp := listAccountIdentitiesResponse{
		Items: make([]accountIdentityResponse, 0, len(items)),
	}
	for _, item := range items {
		resp.Items = append(resp.Items, formatAccountIdentity(item))
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

func (h *accountHandler) handleUnlinkIdentity(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	info, ok := sessionInfoOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	identityID, ok := parsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, "invalid identity id")
		return
	}

	removed, err := h.store.UnlinkUserIdentity(r.Context(), info.User.ID, identityID)
	if err != nil {
		if errors.Is(err, identity.ErrLastIdentity) {
			logAccountSecurityEvent(
				h.logger, r, slog.LevelWarn, "account.identity_unlink_blocked",
				info.User.ID, info.SessionID,
				"identity_id", identityID,
			)
		}
		h.handleAccountStoreError(w, r, "unlink user identity", err)
		return
	}

	logAccountSecurityEvent(
		h.logger, r, slog.LevelInfo, "account.identity_unlinked",
		info.User.ID, info.SessionID,
		"identity_id", removed.ID,
		"provider", providerFromIssuer(removed.Issuer),
		"target", maskIdentityTarget(removed.Issuer, removed.Subject, removed.Email),
	)
	w.WriteHeader(http.StatusNoContent)
}

func (h *accountHandler) handleListSessions(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	info, ok := sessionInfoOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	items, err := h.store.ListUserSessions(r.Context(), info.User.ID)
	if err != nil {
		httpx.HandleStoreError(h.logger, w, r, "list user sessions", err)
		return
	}

	respItems := make([]accountSessionResponse, 0, len(items))
	for _, sess := range items {
		ua := click.SummarizeUserAgent(sess.UserAgent)
		respItems = append(respItems, accountSessionResponse{
			ID:         sess.ID,
			Device:     ua.Device,
			OS:         ua.OS,
			Browser:    ua.Browser,
			LastIP:     sess.LastIP,
			Current:    sess.ID == info.SessionID,
			CreatedAt:  sess.CreatedAt.UTC(),
			LastSeenAt: sess.LastSeenAt.UTC(),
			ExpiresAt:  sess.ExpiresAt.UTC(),
		})
	}
	slices.SortFunc(respItems, compareAccountSessions)
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, listAccountSessionsResponse{Items: respItems})
}

func (h *accountHandler) handleRevokeSession(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	info, ok := sessionInfoOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	sessionID, ok := parsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, "invalid session id")
		return
	}
	if sessionID == info.SessionID {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, identity.ErrCannotRevokeCurrentSession.Error())
		return
	}

	if err := h.store.RevokeUserSession(r.Context(), info.User.ID, sessionID); err != nil {
		h.handleAccountStoreError(w, r, "revoke user session", err)
		return
	}

	logAccountSecurityEvent(
		h.logger, r, slog.LevelInfo, "account.session_revoked",
		info.User.ID, info.SessionID,
		"target_session_id", sessionID,
	)
	w.WriteHeader(http.StatusNoContent)
}

func (h *accountHandler) handleRevokeOtherSessions(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	info, ok := sessionInfoOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	revokedCount, err := h.store.RevokeOtherUserSessions(r.Context(), info.User.ID, info.SessionID)
	if err != nil {
		h.handleAccountStoreError(w, r, "revoke other user sessions", err)
		return
	}

	logAccountSecurityEvent(
		h.logger, r, slog.LevelInfo, "account.other_sessions_revoked",
		info.User.ID, info.SessionID,
		"revoked_count", revokedCount,
	)
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, revokeOtherSessionsResponse{
		RevokedCount: revokedCount,
	})
}

func (h *accountHandler) handleAccountStoreError(w http.ResponseWriter, r *http.Request, op string, err error) {
	switch {
	case errors.Is(err, identity.ErrInvalidUserName):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, identity.ErrInvalidUserName.Error())
	case errors.Is(err, identity.ErrUserNotFound), errors.Is(err, identity.ErrUnauthenticated):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusUnauthorized, "unauthorized")
	case errors.Is(err, identity.ErrIdentityNotFound):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusNotFound, identity.ErrIdentityNotFound.Error())
	case errors.Is(err, identity.ErrSessionNotFound):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusNotFound, identity.ErrSessionNotFound.Error())
	case errors.Is(err, identity.ErrLastIdentity):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusConflict, identity.ErrLastIdentity.Error())
	case errors.Is(err, identity.ErrIdentityAlreadyBound):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusConflict, identity.ErrIdentityAlreadyBound.Error())
	default:
		httpx.HandleStoreError(h.logger, w, r, op, err)
	}
}

func profileDecodeMessage(err error) string {
	if isJSONFieldError(err, "name") {
		return identity.ErrInvalidUserName.Error()
	}
	return decodeErrorMessage(err)
}

func compareAccountSessions(a, b accountSessionResponse) int {
	if a.Current != b.Current {
		if a.Current {
			return -1
		}
		return 1
	}
	if !a.LastSeenAt.Equal(b.LastSeenAt) {
		if a.LastSeenAt.After(b.LastSeenAt) {
			return -1
		}
		return 1
	}
	if a.ID > b.ID {
		return -1
	}
	if a.ID < b.ID {
		return 1
	}
	return 0
}

func formatAccountIdentity(item identity.UserIdentity) accountIdentityResponse {
	provider := providerFromIssuer(item.Issuer)
	var label string
	switch item.Issuer {
	case identity.PhoneIssuer:
		label = identity.MaskPhone(item.Subject)
	case identity.EmailIssuer:
		label = item.Email
		if label == "" {
			label = item.Subject
		}
	case identity.GitHubIssuer:
		label = item.Email
		if label == "" {
			label = "#" + item.Subject
		}
	default:
		label = item.Email
		if label == "" {
			label = item.Subject
		}
	}
	return accountIdentityResponse{
		ID:            item.ID,
		Provider:      provider,
		Issuer:        item.Issuer,
		Label:         label,
		Email:         item.Email,
		EmailVerified: item.EmailVerified,
		CreatedAt:     item.CreatedAt.UTC(),
	}
}

func providerFromIssuer(issuer string) string {
	switch issuer {
	case identity.EmailIssuer:
		return "email"
	case identity.PhoneIssuer:
		return "phone"
	case identity.GitHubIssuer:
		return "github"
	default:
		return "oidc"
	}
}

func maskIdentityTarget(issuer, subject, email string) string {
	switch issuer {
	case identity.PhoneIssuer:
		return identity.MaskPhone(subject)
	case identity.EmailIssuer:
		return identity.MaskEmail(subject)
	default:
		if email != "" {
			return identity.MaskEmail(email)
		}
		return providerFromIssuer(issuer)
	}
}

func logAccountSecurityEvent(logger *slog.Logger, r *http.Request, level slog.Level, event string, userID, sessionID int64, extra ...any) {
	if logger == nil {
		return
	}
	// request_id / client_request_id / trace_id / span_id 由 logx.WrapContext 从 r.Context() 统一注入顶层，此处不重复追加。
	attrs := make([]any, 0, 8+len(extra))
	attrs = append(attrs,
		"event", event,
		"user_id", userID,
		"session_id", sessionID,
		"client_ip", httpx.ClientIPFrom(r.Context()),
	)
	attrs = append(attrs, extra...)
	logger.Log(r.Context(), level, event, attrs...)
}
