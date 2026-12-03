package identity

import (
	"testing"
	"time"
)

func TestInvitationEmailTargetPending(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(time.Hour)
	past := now.Add(-time.Minute)
	base := InvitationEmailTarget{InvitationID: 1, Email: "a@example.com", ExpiresAt: &future}
	if !base.Pending(now) {
		t.Fatal("active invitation should be pending")
	}
	exp := base
	exp.ExpiresAt = &past
	if exp.Pending(now) {
		t.Fatal("expired invitation should not be pending")
	}
	rev := base
	rev.RevokedAt = &now
	if rev.Pending(now) {
		t.Fatal("revoked invitation should not be pending")
	}
	acc := base
	acc.AcceptedAt = &now
	if acc.Pending(now) {
		t.Fatal("accepted invitation should not be pending")
	}
	sup := base
	sup.SupersededAt = &now
	if sup.Pending(now) {
		t.Fatal("superseded invitation should not be pending")
	}
	noEmail := base
	noEmail.Email = ""
	if noEmail.Pending(now) {
		t.Fatal("invitation without email should not be pending")
	}
}
