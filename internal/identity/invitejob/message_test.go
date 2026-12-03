package invitejob

import (
	"strings"
	"testing"

	"ori/internal/identity"
)

func TestBuildInvitationMessage(t *testing.T) {
	msg := BuildInvitationMessage(identity.InvitationEmailTarget{
		InvitationID: 12,
		TenantID:     7,
		TenantName:   "Acme",
		Email:        "alice@example.com",
		Role:         "admin",
		InviterName:  "Bob",
	}, "https://console.example.com", "orii_testtoken123")
	if msg.To != "alice@example.com" {
		t.Fatalf("To = %q, want alice@example.com", msg.To)
	}
	if !strings.Contains(msg.Body, "https://console.example.com/invitations/accept?token=orii_testtoken123") || !strings.Contains(msg.Body, "Acme") {
		t.Fatalf("unexpected body:\n%s", msg.Body)
	}

	fallbackMsg := BuildInvitationMessage(identity.InvitationEmailTarget{
		InvitationID: 12,
		TenantID:     7,
		TenantName:   "Acme",
		Email:        "alice@example.com",
		Role:         "admin",
	}, "https://console.example.com", "")
	if !strings.Contains(fallbackMsg.Body, "https://console.example.com/login") {
		t.Fatalf("fallback message missing /login: %s", fallbackMsg.Body)
	}

	noBaseMsg := BuildInvitationMessage(identity.InvitationEmailTarget{
		InvitationID: 12,
		TenantID:     7,
		Email:        "alice@example.com",
		Role:         "member",
	}, "", "orii_testtoken123")
	if !strings.Contains(noBaseMsg.Body, "组织 #7") || !strings.Contains(noBaseMsg.Body, "组织管理员") {
		t.Fatalf("no-base fallback missing defaults: %s", noBaseMsg.Body)
	}
}
