package invitejob

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"ori/internal/identity"
	"ori/internal/platform/job"
	"ori/internal/platform/mailer"
)

type fakeInvEmailStore struct {
	target identity.InvitationEmailTarget
	err    error
	calls  int
}

func (f *fakeInvEmailStore) GetInvitationEmailTarget(context.Context, int64) (identity.InvitationEmailTarget, error) {
	f.calls++
	return f.target, f.err
}

type fakeMailer struct {
	sent []mailer.Message
	err  error
}

func (f *fakeMailer) Send(_ context.Context, msg mailer.Message) error {
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, msg)
	return nil
}

func TestInvitationEmailHandler(t *testing.T) {
	t.Run("skips when smtp sender is nil", func(t *testing.T) {
		store := &fakeInvEmailStore{}
		h := NewHandler(store, nil, "", nil)
		err := h(context.Background(), job.Job{Payload: []byte(`{"invitation_id":1}`)})
		if !job.IsSkipped(err) {
			t.Fatalf("err = %v, want job.Skip", err)
		}
		if store.calls != 0 {
			t.Fatalf("store.calls = %d, want 0", store.calls)
		}
	})

	t.Run("skips missing or non-pending invitation", func(t *testing.T) {
		sender := &fakeMailer{}
		missingStore := &fakeInvEmailStore{err: identity.ErrInvitationNotFound}
		hMissing := NewHandler(missingStore, sender, "", nil)
		if err := hMissing(context.Background(), job.Job{Payload: []byte(`{"invitation_id":9}`)}); !job.IsSkipped(err) {
			t.Fatalf("missing err = %v, want job.Skip", err)
		}
		if len(sender.sent) != 0 {
			t.Fatalf("sent after missing = %d, want 0", len(sender.sent))
		}

		now := time.Now().UTC()
		revokedStore := &fakeInvEmailStore{target: identity.InvitationEmailTarget{
			InvitationID: 2,
			Email:        "a@example.com",
			RevokedAt:    &now,
		}}
		hRevoked := NewHandler(revokedStore, sender, "", nil)
		if err := hRevoked(context.Background(), job.Job{Payload: []byte(`{"invitation_id":2}`)}); !job.IsSkipped(err) {
			t.Fatalf("revoked err = %v, want job.Skip", err)
		}
		if len(sender.sent) != 0 {
			t.Fatalf("sent after revoked = %d, want 0", len(sender.sent))
		}

		canceledStore := &fakeInvEmailStore{err: context.Canceled}
		hCanceled := NewHandler(canceledStore, sender, "", nil)
		if err := hCanceled(context.Background(), job.Job{Payload: []byte(`{"invitation_id":3}`)}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled err = %v, want context.Canceled", err)
		}
		if len(sender.sent) != 0 {
			t.Fatalf("sent after canceled = %d, want 0", len(sender.sent))
		}
	})

	t.Run("sends message and maps permanent smtp error", func(t *testing.T) {
		sender := &fakeMailer{}
		future := time.Now().UTC().Add(time.Hour)
		target := identity.InvitationEmailTarget{
			InvitationID: 5,
			TenantID:     7,
			TenantName:   "Acme",
			Email:        "bob@example.com",
			Role:         "admin",
			ExpiresAt:    &future,
		}
		h := NewHandler(&fakeInvEmailStore{target: target}, sender, "https://console.example.com", nil)
		if err := h(context.Background(), job.Job{Payload: []byte(`{"invitation_id":5,"token":"orii_worker_tok"}`)}); err != nil {
			t.Fatalf("send err = %v", err)
		}
		if len(sender.sent) != 1 || sender.sent[0].To != "bob@example.com" || !strings.Contains(sender.sent[0].Body, "https://console.example.com/invitations/accept?token=orii_worker_tok") {
			t.Fatalf("sent = %+v", sender.sent)
		}
		if err := h(context.Background(), job.Job{Payload: []byte(`{"invitation_id":5}`)}); err != nil {
			t.Fatalf("send fallback err = %v", err)
		}
		if len(sender.sent) != 2 || !strings.Contains(sender.sent[1].Body, "https://console.example.com/login") {
			t.Fatalf("fallback sent = %+v", sender.sent)
		}

		sender.err = mailer.MarkPermanent(errors.New("550 unknown mailbox"))
		if err := h(context.Background(), job.Job{Payload: []byte(`{"invitation_id":5}`)}); !job.IsPermanent(err) {
			t.Fatalf("5xx err = %v, want job.Permanent", err)
		}
	})
}
