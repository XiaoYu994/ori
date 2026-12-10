package linkapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link/linkmem"
	"ori/internal/tenant"
)

type stubTitleFetcher struct {
	fn func(ctx context.Context, rawURL string) (string, error)
}

func (s stubTitleFetcher) FetchTitleWithCheck(ctx context.Context, rawURL string, _ func(*url.URL) error) (string, error) {
	return s.fn(ctx, rawURL)
}

func TestHandleFetchTitle(t *testing.T) {
	t.Run("success_returns_fetched_title", func(t *testing.T) {
		var gotURL string
		srv := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
			Keys:       allowKey{},
			Authorizer: identity.NewMapAuthorizer(),
			Modules: []console.Module{
				NewLinksModule(newCombinedStore(linkmem.New(), nil), WithTitleFetcher(stubTitleFetcher{
					fn: func(_ context.Context, rawURL string) (string, error) {
						gotURL = rawURL
						return "Example Landing Page", nil
					},
				})),
			},
		})
		rec := doAdminRequest(t, srv.Routes(), http.MethodPost, "/api/v1/links/fetch-title", `{"url":" https://example.com/landing "}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
		}
		if gotURL != "https://example.com/landing" {
			t.Fatalf("fetcher received %q, want trimmed URL", gotURL)
		}
		var resp fetchTitleResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Title != "Example Landing Page" {
			t.Fatalf("title = %q, want %q", resp.Title, "Example Landing Page")
		}
	})

	t.Run("unreachable_or_blocked_target_gracefully_returns_empty_title", func(t *testing.T) {
		srv := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
			Keys:       allowKey{},
			Authorizer: identity.NewMapAuthorizer(),
			Modules: []console.Module{
				NewLinksModule(newCombinedStore(linkmem.New(), nil), WithTitleFetcher(stubTitleFetcher{
					fn: func(context.Context, string) (string, error) {
						return "", errors.New("connection refused")
					},
				})),
			},
		})
		rec := doAdminRequest(t, srv.Routes(), http.MethodPost, "/api/v1/links/fetch-title", `{"url":"https://unreachable.example"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
		}
		if strings.TrimSpace(rec.Body.String()) != `{"title":""}` {
			t.Fatalf("body = %s, want {\"title\":\"\"}", rec.Body.String())
		}
	})

	t.Run("invalid_url_syntax_returns_400_without_calling_fetcher", func(t *testing.T) {
		called := 0
		srv := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
			Keys:       allowKey{},
			Authorizer: identity.NewMapAuthorizer(),
			Modules: []console.Module{
				NewLinksModule(newCombinedStore(linkmem.New(), nil), WithTitleFetcher(stubTitleFetcher{
					fn: func(context.Context, string) (string, error) {
						called++
						return "should not happen", nil
					},
				})),
			},
		})
		for _, body := range []string{
			`{}`,
			`{"url":""}`,
			`{"url":"ftp://example.com/file"}`,
			`{"url":"javascript:alert(1)"}`,
			`{"url":"https://example.com/has space"}`,
			`{"url":123}`,
			`{"url":"https://example.com","extra":true}`,
		} {
			rec := doAdminRequest(t, srv.Routes(), http.MethodPost, "/api/v1/links/fetch-title", body)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("body %s -> status = %d, want 400 (%s)", body, rec.Code, rec.Body.String())
			}
		}
		if called != 0 {
			t.Fatalf("fetcher calls on invalid URLs = %d, want 0", called)
		}
	})

	t.Run("requires_links_write_permission", func(t *testing.T) {
		called := 0
		keys := principalKey{
			testAPIKey: {
				Tenant:    tenant.Tenant{ID: 1},
				ActorKind: identity.ActorAPIKey,
				ActorID:   2,
				Scopes:    []identity.Perm{identity.PermLinksRead},
			},
		}
		srv := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
			Keys:       keys,
			Authorizer: identity.NewMapAuthorizer(),
			Modules: []console.Module{
				NewLinksModule(newCombinedStore(linkmem.New(), nil), WithTitleFetcher(stubTitleFetcher{
					fn: func(context.Context, string) (string, error) {
						called++
						return "x", nil
					},
				})),
			},
		})
		rec := doAdminRequest(t, srv.Routes(), http.MethodPost, "/api/v1/links/fetch-title", `{"url":"https://example.com"}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("read-only key status = %d, want 403 (%s)", rec.Code, rec.Body.String())
		}
		if called != 0 {
			t.Fatalf("fetcher calls for unauthorized key = %d, want 0", called)
		}
	})
}
