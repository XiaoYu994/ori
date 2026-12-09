package link

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizeHost(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "simple subdomain", raw: "go.acme.com", want: "go.acme.com"},
		{name: "uppercase trimmed trailing dot", raw: "  GO.ACME.COM.  ", want: "go.acme.com"},
		{name: "hyphenated punycode label", raw: "xn--go-123.example.co.uk", want: "xn--go-123.example.co.uk"},
		{name: "empty", raw: "", wantErr: true},
		{name: "whitespace inside", raw: "go. acme.com", wantErr: true},
		{name: "with scheme", raw: "https://go.acme.com", wantErr: true},
		{name: "with port", raw: "go.acme.com:8443", wantErr: true},
		{name: "with path", raw: "go.acme.com/r", wantErr: true},
		{name: "double trailing dot", raw: "go.acme.com..", wantErr: true},
		{name: "single label", raw: "acme", wantErr: true},
		{name: "localhost", raw: "localhost", wantErr: true},
		{name: "dot localhost", raw: "go.localhost", wantErr: true},
		{name: "dot local", raw: "go.local", wantErr: true},
		{name: "dot internal", raw: "go.internal", wantErr: true},
		{name: "dot arpa", raw: "1.in-addr.arpa", wantErr: true},
		{name: "ipv4 literal", raw: "127.0.0.1", wantErr: true},
		{name: "ipv6 literal", raw: "::1", wantErr: true},
		{name: "numeric tld", raw: "go.123", wantErr: true},
		{name: "leading hyphen in label", raw: "-go.acme.com", wantErr: true},
		{name: "trailing hyphen in label", raw: "go-.acme.com", wantErr: true},
		{name: "label over 63 bytes", raw: strings.Repeat("a", 64) + ".com", wantErr: true},
		{
			name: "max verifiable host 241 bytes passes",
			raw:  strings.Repeat("a", 60) + "." + strings.Repeat("b", 60) + "." + strings.Repeat("c", 60) + "." + strings.Repeat("d", 54) + ".com",
			want: strings.Repeat("a", 60) + "." + strings.Repeat("b", 60) + "." + strings.Repeat("c", 60) + "." + strings.Repeat("d", 54) + ".com",
		},
		{
			name:    "host over 241 bytes rejected so _ori-verify prefix stays within 253 bytes",
			raw:     strings.Repeat("a", 60) + "." + strings.Repeat("b", 60) + "." + strings.Repeat("c", 60) + "." + strings.Repeat("d", 55) + ".com",
			wantErr: true,
		},
		{name: "non ascii", raw: "短链.example.com", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeHost(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("NormalizeHost(%q) = %q, nil, want error", tt.raw, got)
				}
				var verr *ValidationError
				if !errors.As(err, &verr) || verr.Field != "host" {
					t.Fatalf("err = %v, want *ValidationError on field host", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeHost(%q): %v", tt.raw, err)
			}
			if got != tt.want {
				t.Errorf("NormalizeHost(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

func TestNormalizeRequestHost(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{"go.acme.com", "go.acme.com"},
		{"GO.ACME.COM:8080", "go.acme.com"},
		{"go.acme.com.", "go.acme.com"},
		{"localhost:8080", "localhost"},
		{"127.0.0.1:8080", "127.0.0.1"},
		{"[::1]:8080", "::1"},
		{"::1", "::1"},
		{"", ""},
		{"go.acme.com:abc", ""},
		{"go.acme.com:70000", ""},
		{"go.acme.com/evil", ""},
		{"go.acme.com@evil", ""},
		{"..evil.com", ""},
		{"-evil.com", ""},
		{"evil-.com", ""},
		{"a.-b.com", ""},
		{"a-.b.com", ""},
		{"bad host", ""},
		{strings.Repeat("a", 64) + ".com", ""},
	}
	for _, tt := range tests {
		if got := NormalizeRequestHost(tt.raw); got != tt.want {
			t.Errorf("NormalizeRequestHost(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

func TestGenerateVerificationTokenAndTXTHost(t *testing.T) {
	tok, err := GenerateVerificationToken()
	if err != nil {
		t.Fatalf("GenerateVerificationToken: %v", err)
	}
	if !strings.HasPrefix(tok, VerifyTokenPrefix) || len(tok) != len(VerifyTokenPrefix)+32 {
		t.Fatalf("unexpected token %q", tok)
	}
	if got := VerifyTXTRecordHost("go.acme.com"); got != "_ori-verify.go.acme.com" {
		t.Fatalf("VerifyTXTRecordHost = %q", got)
	}
}

func FuzzNormalizeHost(f *testing.F) {
	for _, seed := range []string{"go.acme.com", "GO.ACME.COM.", "https://go.acme.com", "127.0.0.1", "go.acme.com:8080", "localhost", "-a.com"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		host, err := NormalizeHost(raw)
		if err != nil {
			return
		}
		if host != strings.ToLower(host) || len(host) < 4 || len(host) > MaxDomainHostBytes {
			t.Fatalf("NormalizeHost(%q) produced invalid normalized host %q", raw, host)
		}
		if NormalizeRequestHost(host) != host {
			t.Fatalf("NormalizeRequestHost(%q) != %q", host, host)
		}
	})
}

func TestIsCustomDomainHost(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{host: "go.acme.com", want: true},
		{host: "s.hub.smallfish.cloud", want: true},
		{host: "127.0.0.1", want: false},
		{host: "203.0.113.10", want: false},
		{host: "::1", want: false},
		{host: "localhost", want: false},
		{host: "ori", want: false},
		{host: "foo.local", want: false},
		{host: "foo.localhost", want: false},
		{host: "foo.internal", want: false},
		{host: "foo.arpa", want: false},
		{host: "", want: false},
	}
	for _, tt := range tests {
		if got := IsCustomDomainHost(tt.host); got != tt.want {
			t.Errorf("IsCustomDomainHost(%q) = %v, want %v", tt.host, got, tt.want)
		}
	}
}

func BenchmarkNormalizeRequestHost(b *testing.B) {
	const h = "go.acme.com"
	for range b.N {
		if got := NormalizeRequestHost(h); got != h {
			b.Fatal(got)
		}
	}
}
