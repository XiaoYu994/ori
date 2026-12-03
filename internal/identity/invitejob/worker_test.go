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
}

func (f fakeInvEmailStore) GetInvitationEmailTarget(context.Context, int64) (identity.InvitationEmailTarget, error) {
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
		h := NewHandler(fakeInvEmailStore{}, nil, "", nil)
		err := h(context.Background(), job.Job{Payload: []byte(`{"invitation_id":1}`)})
		if !job.IsSkipped(err) {
			t.Fatalf("err = %v, want job.Skip", err)
		}
	})

	t.Run("skips missing or non-pending invitation", func(t *testing.T) {
		sender := &fakeMailer{}
		hMissing := NewHandler(fakeInvEmailStore{err: identity.ErrInvitationNotFound}, sender, "", nil)
		if err := hMissing(context.Background(), job.Job{Payload: []byte(`{"invitation_id":9}`)}); !job.IsSkipped(err) {
			t.Fatalf("missing err = %v, want job.Skip", err)
		}

		now := time.Now().UTC()
		hRevoked := NewHandler(fakeInvEmailStore{target: identity.InvitationEmailTarget{
			InvitationID: 2,
			Email:        "a@example.com",
			RevokedAt:    &now,
		}}, sender, "", nil)
		if err := hRevoked(context.Background(), job.Job{Payload: []byte(`{"invitation_id":2}`)}); !job.IsSkipped(err) {
			t.Fatalf("revoked err = %v, want job.Skip", err)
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
		h := NewHandler(fakeInvEmailStore{target: target}, sender, "https://console.example.com", nil)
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
