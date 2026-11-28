package identity

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNormalizeUserName(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "trimmed", in: "  Alice Chen  ", want: "Alice Chen"},
		{name: "cjk within limit", in: strings.Repeat("张", 33), want: strings.Repeat("张", 33)},
		{name: "empty", in: "   ", wantErr: true},
		{name: "control char", in: "Alice\nBob", wantErr: true},
		{name: "over 100 bytes", in: strings.Repeat("a", MaxUserNameBytes+1), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeUserName(tt.in)
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidUserName) {
					t.Fatalf("err = %v, want ErrInvalidUserName", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeUserName: %v", err)
			}
			if got != tt.want {
				t.Errorf("got = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNormalizeSessionMeta(t *testing.T) {
	longCJK := strings.Repeat("中", 200) // 600 bytes
	got := NormalizeSessionMeta(SessionMeta{
		UserAgent: "  Mozilla/5.0\x00 " + longCJK + "\xff  ",
		ClientIP:  " ::ffff:203.0.113.7 ",
	})
	if len(got.UserAgent) > MaxSessionUserAgentBytes {
		t.Fatalf("ua length = %d, exceeds %d", len(got.UserAgent), MaxSessionUserAgentBytes)
	}
	if !utf8.ValidString(got.UserAgent) {
		t.Fatal("ua contains invalid UTF-8")
	}
	if strings.ContainsRune(got.UserAgent, '\x00') {
		t.Fatal("ua still contains control character")
	}
	if got.ClientIP != "203.0.113.7" {
		t.Errorf("ClientIP = %q, want 203.0.113.7", got.ClientIP)
	}

	invalidIP := NormalizeSessionMeta(SessionMeta{
		UserAgent: "curl/8.0",
		ClientIP:  "not-an-ip",
	})
	if invalidIP.ClientIP != "" || invalidIP.UserAgent != "curl/8.0" {
		t.Errorf("invalidIP meta = %+v", invalidIP)
	}

	ipv6 := NormalizeSessionMeta(SessionMeta{
		ClientIP: "2001:db8::1",
	})
	if ipv6.ClientIP != "2001:db8::1" {
		t.Errorf("ipv6 ClientIP = %q, want 2001:db8::1", ipv6.ClientIP)
	}
}

func TestSessionMetaContextRoundTrip(t *testing.T) {
	if got := SessionMetaFrom(nil); got != (SessionMeta{}) { //nolint:staticcheck // 验证 nil context 兜底行为
		t.Fatalf("nil SessionMetaFrom = %+v, want zero", got)
	}
	want := SessionMeta{UserAgent: "Mozilla/5.0", ClientIP: "198.51.100.2"}
	ctx := WithSessionMeta(context.Background(), want)
	if got := SessionMetaFrom(ctx); got != want {
		t.Fatalf("SessionMetaFrom = %+v, want %+v", got, want)
	}
}
