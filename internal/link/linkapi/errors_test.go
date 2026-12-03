package linkapi

import (
	"fmt"
	"net/http"
	"testing"

	"ori/internal/link"
)

func TestMapErrorAndFieldDetails(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantField  string
	}{
		{
			name:       "link validation url",
			err:        &link.ValidationError{Field: "url", Reason: "url is required"},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidURL,
			wantField:  "url",
		},
		{
			name:       "link validation tag_ids",
			err:        &link.ValidationError{Field: "tag_ids", Reason: "too many tags"},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidTagIDs,
			wantField:  "tag_ids",
		},
		{
			name:       "tag conflict sets name field",
			err:        fmt.Errorf("rename tag: %w", link.ErrTagConflict),
			wantStatus: http.StatusConflict,
			wantCode:   CodeTagConflict,
			wantField:  "name",
		},
		{
			name:       "link validation code",
			err:        &link.ValidationError{Field: "code", Reason: "invalid slug"},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidCode,
			wantField:  "code",
		},
		{
			name:       "link validation host",
			err:        &link.ValidationError{Field: "host", Reason: "invalid host"},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidDomainHost,
			wantField:  "host",
		},
		{
			name:       "link validation domain_id",
			err:        &link.ValidationError{Field: "domain_id", Reason: "invalid domain_id"},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidDomainID,
			wantField:  "domain_id",
		},
		{
			name:       "link code conflict",
			err:        link.ErrCodeConflict,
			wantStatus: http.StatusConflict,
			wantCode:   CodeLinkCodeConflict,
			wantField:  "code",
		},
		{
			name:       "link code ambiguous",
			err:        link.ErrAmbiguousCode,
			wantStatus: http.StatusConflict,
			wantCode:   CodeLinkCodeAmbiguous,
		},
		{
			name:       "domain not found",
			err:        link.ErrDomainNotFound,
			wantStatus: http.StatusNotFound,
			wantCode:   CodeDomainNotFound,
		},
		{
			name:       "domain not verified",
			err:        link.ErrDomainNotVerified,
			wantStatus: http.StatusConflict,
			wantCode:   CodeDomainNotVerified,
			wantField:  "domain_id",
		},
		{
			name:       "domain conflict",
			err:        link.ErrDomainConflict,
			wantStatus: http.StatusConflict,
			wantCode:   CodeDomainConflict,
			wantField:  "host",
		},
		{
			name:       "domain limit exceeded",
			err:        link.ErrDomainLimitExceeded,
			wantStatus: http.StatusForbidden,
			wantCode:   CodeDomainLimitExceeded,
		},
		{
			name:       "domain in use",
			err:        link.ErrDomainInUse,
			wantStatus: http.StatusConflict,
			wantCode:   CodeDomainInUse,
		},
		{
			name:       "domain reserved",
			err:        link.ErrDomainReserved,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeDomainReserved,
			wantField:  "host",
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
			gotField, _ := mapped.Details["field"].(string)
			if gotField != tt.wantField {
				t.Errorf("details.field = %q, want %q", gotField, tt.wantField)
			}
		})
	}
}
