package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"ori/internal/demo"
)

func TestParseDemoCommand(t *testing.T) {
	t.Run("seed without reset", func(t *testing.T) {
		var stderr bytes.Buffer
		opts, ok, err := parseDemoCommand([]string{"seed"}, &stderr)
		if err != nil || !ok {
			t.Fatalf("parseDemoCommand = (%+v, %v, %v), want ok", opts, ok, err)
		}
		if opts.reset {
			t.Fatal("expected reset=false")
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %s", stderr.String())
		}
	})

	t.Run("seed with reset", func(t *testing.T) {
		var stderr bytes.Buffer
		opts, ok, err := parseDemoCommand([]string{"seed", "--reset"}, &stderr)
		if err != nil || !ok {
			t.Fatalf("parseDemoCommand = (%+v, %v, %v), want ok", opts, ok, err)
		}
		if !opts.reset {
			t.Fatal("expected reset=true")
		}
	})

	t.Run("unknown subcommand returns errUsage", func(t *testing.T) {
		var stderr bytes.Buffer
		_, ok, err := parseDemoCommand([]string{"purge"}, &stderr)
		if ok || !errors.Is(err, errUsage) {
			t.Fatalf("parseDemoCommand = (%v, %v), want false and errUsage", ok, err)
		}
	})
}

func TestPrintDemoSeedResult(t *testing.T) {
	var out bytes.Buffer
	err := printDemoSeedResult(&out, demo.SeedResult{
		AlreadySeeded: true,
		Orgs: []demo.SeededOrg{
			{ID: 1, Name: demo.TeamOrgName, ExternalID: demo.TeamOrgExternalID, LinkCount: 20, LinkUsage: 2, LinkQuota: 1000},
		},
	})
	if err != nil {
		t.Fatalf("printDemoSeedResult: %v", err)
	}
	text := out.String()
	if !strings.Contains(text, "already initialized") || !strings.Contains(text, "demo-owner@ori.local") {
		t.Fatalf("unexpected output:\n%s", text)
	}
}
