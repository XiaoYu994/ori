package linkmem

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"ori/internal/link"
)

func TestStoreCreateAndGetByCode(t *testing.T) {
	store := New()
	ctx := context.Background()

	l, err := link.NewLink("https://example.com", nil)
	if err != nil {
		t.Fatalf("NewLink returned error: %v", err)
	}
	if err := store.Create(ctx, l); err != nil {
		t.Fatalf("Create returned error: %v", err)
	}

	if l.ID != 1 {
		t.Errorf("ID = %d, want 1", l.ID)
	}
	if len(l.Code) != link.CodeLength {
		t.Errorf("Code length = %d, want %d", len(l.Code), link.CodeLength)
	}
	if l.CreatedAt.IsZero() {
		t.Error("CreatedAt is zero")
	}

	got, err := store.GetByHostCode(ctx, "", l.Code)
	if err != nil {
		t.Fatalf("GetByHostCode returned error: %v", err)
	}
	if got.URL != l.URL {
		t.Errorf("URL = %q, want %q", got.URL, l.URL)
	}
}

func TestStoreGetByCodeNotFound(t *testing.T) {
	store := New()

	_, err := store.GetByHostCode(context.Background(), "", "missing")
	if !errors.Is(err, link.ErrNotFound) {
		t.Errorf("GetByHostCode error = %v, want link.ErrNotFound", err)
	}
}

func TestStoreGetByCodeReturnsCopy(t *testing.T) {
	store := New()
	ctx := context.Background()

	l, err := link.NewLink("https://example.com", nil)
	if err != nil {
		t.Fatalf("NewLink returned error: %v", err)
	}
	if err := store.Create(ctx, l); err != nil {
		t.Fatalf("Create returned error: %v", err)
	}

	got, err := store.GetByHostCode(ctx, "", l.Code)
	if err != nil {
		t.Fatalf("GetByHostCode returned error: %v", err)
	}
	got.URL = "https://changed.example"

	again, err := store.GetByHostCode(ctx, "", l.Code)
	if err != nil {
		t.Fatalf("second GetByHostCode returned error: %v", err)
	}
	if again.URL != "https://example.com" {
		t.Errorf("stored URL changed to %q", again.URL)
	}
}

func TestStoreConcurrentCreate(t *testing.T) {
	store := New()
	ctx := context.Background()
	const n = 100

	var wg sync.WaitGroup
	codes := make([]string, n)
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			l, err := link.NewLink("https://example.com", nil)
			if err != nil {
				errs[i] = err
				return
			}
			if err := store.Create(ctx, l); err != nil {
				errs[i] = err
				return
			}
			codes[i] = l.Code
		})
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d: %v", i, err)
		}
	}

	seen := make(map[string]bool, n)
	for _, code := range codes {
		if seen[code] {
			t.Errorf("duplicate code %q", code)
		}
		seen[code] = true
		if _, err := store.GetByHostCode(ctx, "", code); err != nil {
			t.Errorf("GetByHostCode(%q) returned error: %v", code, err)
		}
	}
}

func TestStoreContextCanceled(t *testing.T) {
	store := New()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	l, err := link.NewLink("https://example.com", nil)
	if err != nil {
		t.Fatalf("NewLink returned error: %v", err)
	}
	if err := store.Create(ctx, l); !errors.Is(err, context.Canceled) {
		t.Errorf("Create error = %v, want context.Canceled", err)
	}
	if _, err := store.GetByHostCode(ctx, "", "1"); !errors.Is(err, context.Canceled) {
		t.Errorf("GetByHostCode error = %v, want context.Canceled", err)
	}
}

func TestStoreExpiresAt(t *testing.T) {
	tests := []struct {
		name           string
		expiresIn      time.Duration
		mutateCaller   bool
		mutateReturned bool
		wantNotFound   bool
	}{
		{"caller mutation stays stored", time.Hour, true, false, false},
		{"returned mutation stays stored", time.Hour, false, true, false},
		{"past is not found", -time.Minute, false, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := New()
			ctx := context.Background()
			at := time.Now().Add(tt.expiresIn).UTC()

			var l *link.Link
			var err error
			if tt.wantNotFound {
				l, err = link.NewLink("https://example.com/past", nil)
				if err != nil {
					t.Fatalf("NewLink: %v", err)
				}
				l.ExpiresAt = &at
			} else {
				l, err = link.NewLink("https://example.com/future", &at)
				if err != nil {
					t.Fatalf("NewLink: %v", err)
				}
			}
			if err := store.Create(ctx, l); err != nil {
				t.Fatalf("Create: %v", err)
			}
			if tt.mutateCaller {
				*l.ExpiresAt = l.ExpiresAt.Add(-2 * time.Hour)
			}

			got, err := store.GetByHostCode(ctx, "", l.Code)
			if tt.wantNotFound {
				if !errors.Is(err, link.ErrNotFound) {
					t.Errorf("GetByHostCode error = %v, want link.ErrNotFound", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("GetByHostCode: %v", err)
			}
			if got.ExpiresAt == nil || !got.ExpiresAt.Equal(at) {
				t.Fatalf("ExpiresAt = %v, want %v", got.ExpiresAt, at)
			}
			if !tt.mutateReturned {
				return
			}
			*got.ExpiresAt = time.Now().Add(-time.Hour)
			again, err := store.GetByHostCode(ctx, "", l.Code)
			if err != nil {
				t.Fatalf("second GetByHostCode: %v", err)
			}
			if again.ExpiresAt == nil || !again.ExpiresAt.Equal(at) {
				t.Errorf("stored ExpiresAt = %v, want %v", again.ExpiresAt, at)
			}
		})
	}
}

func TestStoreCustomDomainAndSlug(t *testing.T) {
	store := New()
	ctx := context.Background()
	store.RegisterVerifiedDomain(10, "go.acme.com")

	did := int64(10)
	l1, _ := link.NewLink("https://acme.example/launch", nil)
	l1.DomainID = &did
	l1.Code = "launch"
	if err := store.Create(ctx, l1); err != nil {
		t.Fatalf("Create custom domain link: %v", err)
	}
	if l1.DomainHost != "go.acme.com" {
		t.Fatalf("DomainHost = %q, want go.acme.com", l1.DomainHost)
	}

	// 同域名同 slug 冲突。
	dup, _ := link.NewLink("https://acme.example/other", nil)
	dup.DomainID = &did
	dup.Code = "launch"
	if err := store.Create(ctx, dup); !errors.Is(err, link.ErrCodeConflict) {
		t.Fatalf("duplicate slug err = %v, want ErrCodeConflict", err)
	}

	// 默认域名允许同名 slug，且与自定义域名隔离。
	def, _ := link.NewLink("https://default.example/launch", nil)
	def.Code = "launch"
	if err := store.Create(ctx, def); err != nil {
		t.Fatalf("Create default domain link: %v", err)
	}

	gotCustom, err := store.GetByHostCode(ctx, "go.acme.com", "launch")
	if err != nil || gotCustom.URL != "https://acme.example/launch" {
		t.Fatalf("custom get = (%+v, %v)", gotCustom, err)
	}
	gotDef, err := store.GetByHostCode(ctx, "", "launch")
	if err != nil || gotDef.URL != "https://default.example/launch" {
		t.Fatalf("default get = (%+v, %v)", gotDef, err)
	}
	if ok, err := store.IsVerifiedDomain(ctx, "go.acme.com"); err != nil || !ok {
		t.Fatalf("IsVerifiedDomain = (%v, %v)", ok, err)
	}
}
