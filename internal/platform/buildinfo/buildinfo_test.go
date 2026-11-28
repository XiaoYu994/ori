package buildinfo

import (
	"runtime/debug"
	"testing"
)

func TestResolve(t *testing.T) {
	tests := []struct {
		name       string
		version    string
		commit     string
		buildTime  string
		goVersion  string
		bi         *debug.BuildInfo
		want       Info
		wantString string
	}{
		{
			name:      "explicit ldflags",
			version:   "v1.4.2",
			commit:    "1234567890abcdef1234567890abcdef12345678",
			buildTime: "2026-11-27T12:00:00Z",
			goVersion: "go1.27.3",
			want: Info{
				Version:   "v1.4.2",
				Commit:    "1234567890ab",
				BuildTime: "2026-11-27T12:00:00Z",
				GoVersion: "go1.27.3",
			},
			wantString: "v1.4.2 (commit=1234567890ab, built=2026-11-27T12:00:00Z, go=go1.27.3)",
		},
		{
			name:      "vcs fallback truncates and marks dirty",
			version:   "",
			commit:    "",
			buildTime: "",
			goVersion: "go1.27.4",
			bi: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "abcdef1234567890fedcba"},
					{Key: "vcs.time", Value: "2026-11-27T08:30:00Z"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: Info{
				Version:   "dev",
				Commit:    "abcdef123456",
				BuildTime: "2026-11-27T08:30:00Z",
				GoVersion: "go1.27.4",
				Dirty:     true,
			},
			wantString: "dev (commit=abcdef123456-dirty, built=2026-11-27T08:30:00Z, go=go1.27.4)",
		},
		{
			name:      "short commit kept intact",
			version:   "v0.9.0",
			commit:    "abc1234",
			buildTime: "2026-11-27T09:00:00Z",
			goVersion: "go1.27.3",
			bi: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "should-not-override"},
					{Key: "vcs.time", Value: "2026-01-01T00:00:00Z"},
				},
			},
			want: Info{
				Version:   "v0.9.0",
				Commit:    "abc1234",
				BuildTime: "2026-11-27T09:00:00Z",
				GoVersion: "go1.27.3",
			},
			wantString: "v0.9.0 (commit=abc1234, built=2026-11-27T09:00:00Z, go=go1.27.3)",
		},
		{
			name:      "all empty falls back to defaults",
			goVersion: "",
			bi:        nil,
			want: Info{
				Version:   "dev",
				Commit:    "unknown",
				BuildTime: "unknown",
				GoVersion: "unknown",
			},
			wantString: "dev (commit=unknown, built=unknown, go=unknown)",
		},
		{
			name:      "dirty without known commit omits dirty suffix",
			version:   "dev",
			commit:    "",
			buildTime: "",
			goVersion: "go1.27.4",
			bi: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: Info{
				Version:   "dev",
				Commit:    "unknown",
				BuildTime: "unknown",
				GoVersion: "go1.27.4",
				Dirty:     true,
			},
			wantString: "dev (commit=unknown, built=unknown, go=go1.27.4)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolve(tt.version, tt.commit, tt.buildTime, tt.goVersion, tt.bi)
			if got != tt.want {
				t.Fatalf("resolve() = %+v, want %+v", got, tt.want)
			}
			if s := got.String(); s != tt.wantString {
				t.Fatalf("String() = %q, want %q", s, tt.wantString)
			}
		})
	}
}
