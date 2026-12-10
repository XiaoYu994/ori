package identityapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
)

func TestMapErrorAndFieldDetails(t *testing.T) {
	tests := []struct {
		name           string
		err            error
		wantStatus     int
		wantCode       string
		wantField      string
		wantRetryAfter float64
	}{
		{
			name:       "invalid email sets email field",
			err:        identity.ErrInvalidEmail,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidEmail,
			wantField:  "email",
		},
		{
			name:           "otp cooldown sets retry_after",
			err:            identity.OTPRetryAfterError{Err: identity.ErrOTPCooldown, RetryAfter: 1200 * time.Millisecond},
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       CodeOTPCooldown,
			wantRetryAfter: 2,
		},
		{
			name:       "org delete confirm mismatch sets confirm_name field",
			err:        fmt.Errorf("delete org: %w", identity.ErrOrgDeleteConfirmMismatch),
			wantStatus: http.StatusBadRequest,
			wantCode:   console.CodeInvalidRequest,
			wantField:  "confirm_name",
		},
		{
			name:       "invitation expires_at not future sets expires_at field",
			err:        identity.ErrInvitationExpiresNotFuture,
			wantStatus: http.StatusBadRequest,
			wantCode:   console.CodeInvalidExpiresAt,
			wantField:  "expires_at",
		},
		{
			name:       "invitation pending sets email field",
			err:        identity.ErrInvitationPending,
			wantStatus: http.StatusConflict,
			wantCode:   CodeInvitationPending,
			wantField:  "email",
		},
		{
			name:       "protected demo org maps to DEMO_SANDBOX_RESTRICTED with English sentinel message",
			err:        identity.ErrOrgProtected,
			wantStatus: http.StatusForbidden,
			wantCode:   console.CodeDemoSandboxRestricted,
		},
		{
			name:       "wrapped provider unavailable hides internal upstream error details",
			err:        fmt.Errorf("%w: dial tcp 10.0.0.9:443: upstream secret-endpoint refused", identity.ErrProviderUnavailable),
			wantStatus: http.StatusBadGateway,
			wantCode:   CodeProviderUnavailable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mapped, ok := MapError(tt.err)
			if !ok {
				t.Fatalf("MapError(%v) = false, want true", tt.err)
			}
			if mapped.Status != tt.wantStatus {
				t.Errorf("status = %d, want %d", mapped.Status, tt.wantStatus)
			}
			if mapped.Code != tt.wantCode {
				t.Errorf("code = %q, want %q", mapped.Code, tt.wantCode)
			}
			if tt.wantCode == CodeProviderUnavailable && mapped.Message != identity.ErrProviderUnavailable.Error() {
				t.Errorf("message = %q, want %q without upstream details", mapped.Message, identity.ErrProviderUnavailable.Error())
			}
			if tt.wantCode == console.CodeDemoSandboxRestricted && mapped.Message != identity.ErrOrgProtected.Error() {
				t.Errorf("message = %q, want %q", mapped.Message, identity.ErrOrgProtected.Error())
			}
			gotField, _ := mapped.Details["field"].(string)
			if gotField != tt.wantField {
				t.Errorf("details.field = %q, want %q", gotField, tt.wantField)
			}
			if tt.wantRetryAfter > 0 {
				gotRetry, _ := mapped.Details["retry_after"].(int)
				if float64(gotRetry) != tt.wantRetryAfter {
					t.Errorf("details.retry_after = %v, want %v", mapped.Details["retry_after"], tt.wantRetryAfter)
				}
			}
		})
	}
}
