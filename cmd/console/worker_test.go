package main

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestParseWorkerArgs(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantOK     bool
		wantUsage  bool
		wantConfig string
	}{
		{
			name:   "no flags",
			args:   nil,
			wantOK: true,
		},
		{
			name:       "with config flag",
			args:       []string{"--config", "/etc/ori.yaml"},
			wantOK:     true,
			wantConfig: "/etc/ori.yaml",
		},
		{
			name:   "help flag",
			args:   []string{"-h"},
			wantOK: false,
		},
		{
			name:      "rejects extra positional args",
			args:      []string{"extra"},
			wantOK:    false,
			wantUsage: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			opts, ok, err := parseWorkerArgs(tt.args, &stderr)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v (err=%v)", ok, tt.wantOK, err)
			}
			if tt.wantUsage && !errors.Is(err, errUsage) {
				t.Fatalf("err = %v, want errUsage", err)
			}
			if !tt.wantUsage && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if opts.configPath != tt.wantConfig {
				t.Fatalf("configPath = %q, want %q", opts.configPath, tt.wantConfig)
			}
		})
	}
}

func TestStripLeadingConfigFlagAndParseConfigCommand(t *testing.T) {
	cfg, rest, err := stripLeadingConfigFlag([]string{"--config", "/tmp/a.yaml", "key", "issue"})
	if err != nil || cfg != "/tmp/a.yaml" || len(rest) != 2 || rest[0] != "key" {
		t.Fatalf("stripLeadingConfigFlag = (%q, %v, %v)", cfg, rest, err)
	}
	cfg, rest, err = stripLeadingConfigFlag([]string{"--config=/tmp/b.yaml", "serve"})
	if err != nil || cfg != "/tmp/b.yaml" || len(rest) != 1 || rest[0] != "serve" {
		t.Fatalf("stripLeadingConfigFlag(=) = (%q, %v, %v)", cfg, rest, err)
	}
	if _, _, err := stripLeadingConfigFlag([]string{"--config"}); !errors.Is(err, errUsage) {
		t.Fatalf("missing config value err = %v, want errUsage", err)
	}

	var stderr bytes.Buffer
	dumpOpts, ok, err := parseConfigCommand([]string{"dump", "--config", "/tmp/c.yaml", "--format", "text"}, &stderr)
	if !ok || err != nil || dumpOpts.configPath != "/tmp/c.yaml" || dumpOpts.format != "text" {
		t.Fatalf("parseConfigCommand = (%+v, %v, %v)", dumpOpts, ok, err)
	}
	if _, ok, err := parseConfigCommand([]string{"unknown"}, &stderr); ok || !errors.Is(err, errUsage) {
		t.Fatalf("parseConfigCommand(unknown) = (%v, %v), want errUsage", ok, err)
	}
}

func TestDrainCleanupBatches(t *testing.T) {
	var calls int
	counts := []int64{5, 5, 2}
	total, err := drainCleanupBatches(context.Background(), 5, 10, func(_ context.Context, limit int) (int64, error) {
		if limit != 5 {
			t.Fatalf("limit = %d, want 5", limit)
		}
		n := counts[calls]
		calls++
		return n, nil
	})
	if err != nil {
		t.Fatalf("drainCleanupBatches error = %v", err)
	}
	if total != 12 || calls != 3 {
		t.Errorf("total=%d calls=%d, want (12, 3)", total, calls)
	}
}
