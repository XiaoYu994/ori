package link

import (
	"strings"
	"testing"
)

func TestGenerateCode(t *testing.T) {
	const n = 1000
	seen := make(map[string]struct{}, n)
	for range n {
		code, err := GenerateCode()
		if err != nil {
			t.Fatalf("GenerateCode: %v", err)
		}
		if len(code) != CodeLength {
			t.Fatalf("len(code) = %d, want %d", len(code), CodeLength)
		}
		for j := range code {
			if strings.IndexByte(alphabet, code[j]) < 0 {
				t.Fatalf("code %q contains invalid character %q", code, code[j])
			}
		}
		if _, ok := seen[code]; ok {
			t.Fatalf("duplicate code %q", code)
		}
		seen[code] = struct{}{}
	}
}

func TestValidCode(t *testing.T) {
	tests := []struct {
		name string
		code string
		want bool
	}{
		{"valid", "AbC123xy", true},
		{"digits only", "12345678", true},
		{"too short", "AbC123x", false},
		{"too long", "AbC123xyZ", false},
		{"invalid character", "AbC123-y", false},
		{"empty", "", false},
		{"space", "AbC 23xy", false},
		{"non ascii", "AbC123é", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ValidCode(tt.code); got != tt.want {
				t.Errorf("ValidCode(%q) = %v, want %v", tt.code, got, tt.want)
			}
		})
	}
}

/*
FuzzValidCode 锁住短码格式：长度必须是 CodeLength，并且每个字节都在字母表里。
go test 只跑种子。持续生成输入用 go test -fuzz=FuzzValidCode。
*/
func FuzzValidCode(f *testing.F) {
	f.Add("AbC123xy")
	f.Add("12345678")
	f.Add("")
	f.Add("AbC123x")
	f.Add("AbC123xyZ")
	f.Add("AbC123-y")
	f.Add("AbC 23xy")
	f.Add("AbC123é")
	f.Fuzz(func(t *testing.T, code string) {
		got := ValidCode(code)
		want := len(code) == CodeLength
		if want {
			for i := range len(code) {
				if strings.IndexByte(alphabet, code[i]) < 0 {
					want = false
					break
				}
			}
		}
		if got != want {
			t.Fatalf("ValidCode(%q) = %v, want %v", code, got, want)
		}
	})
}

func BenchmarkValidCode(b *testing.B) {
	const code = "AbC123xy"
	for range b.N {
		ValidCode(code)
	}
}

func BenchmarkGenerateCode(b *testing.B) {
	for range b.N {
		code, err := GenerateCode()
		if err != nil {
			b.Fatal(err)
		}
		if len(code) != CodeLength {
			b.Fatalf("len = %d", len(code))
		}
	}
}

func TestValidSlugAndCustomSlug(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		wantValid bool
		wantSlug  string
		wantErr   bool
	}{
		{name: "standard 8-char code", raw: "AbC123xy", wantValid: true, wantSlug: "AbC123xy"},
		{name: "short 3 chars", raw: "app", wantValid: true, wantSlug: "", wantErr: true},
		{name: "3 chars non reserved", raw: "go1", wantValid: true, wantSlug: "go1"},
		{name: "with hyphen and underscore", raw: "  launch_2026-v1  ", wantValid: false, wantSlug: "launch_2026-v1"},
		{name: "max 64 chars", raw: strings.Repeat("a", 64), wantValid: true, wantSlug: strings.Repeat("a", 64)},
		{name: "65 chars too long", raw: strings.Repeat("a", 65), wantValid: false, wantErr: true},
		{name: "2 chars too short", raw: "ab", wantValid: false, wantErr: true},
		{name: "leading hyphen", raw: "-launch", wantValid: false, wantErr: true},
		{name: "trailing underscore", raw: "launch_", wantValid: false, wantErr: true},
		{name: "reserved uppercase", raw: "API", wantValid: true, wantErr: true},
		{name: "reserved healthz", raw: "healthz", wantValid: true, wantErr: true},
		{name: "reserved r", raw: "r", wantValid: false, wantErr: true},
		{name: "slash rejected", raw: "a/b", wantValid: false, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ValidSlug(tt.raw); got != tt.wantValid {
				t.Errorf("ValidSlug(%q) = %v, want %v", tt.raw, got, tt.wantValid)
			}
			gotSlug, err := ValidateCustomSlug(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ValidateCustomSlug(%q) = %q, nil, want error", tt.raw, gotSlug)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateCustomSlug(%q): %v", tt.raw, err)
			}
			if gotSlug != tt.wantSlug {
				t.Errorf("ValidateCustomSlug(%q) = %q, want %q", tt.raw, gotSlug, tt.wantSlug)
			}
		})
	}
}

func FuzzValidSlug(f *testing.F) {
	for _, seed := range []string{"abc", "launch-2026_v1", "a", strings.Repeat("Z", 64), strings.Repeat("Z", 65), "-bad", "bad_", "api", "r", "a/b"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got := ValidSlug(s)
		want := len(s) >= MinSlugLength && len(s) <= MaxSlugLength && isBase62Byte(s[0]) && isBase62Byte(s[len(s)-1])
		if want {
			for i := 1; i < len(s)-1; i++ {
				if !isSlugBodyByte(s[i]) {
					want = false
					break
				}
			}
		}
		if got != want {
			t.Fatalf("ValidSlug(%q) = %v, want %v", s, got, want)
		}
		if ValidLookupCode(s) != got {
			t.Fatalf("ValidLookupCode(%q) != ValidSlug", s)
		}
	})
}
