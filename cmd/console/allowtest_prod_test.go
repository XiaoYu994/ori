//go:build !devtest

package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestProdRejectsAllowTestHostFlag(t *testing.T) {
	t.Run("serve", func(t *testing.T) {
		var stderr bytes.Buffer
		if _, ok, err := parseServeArgs([]string{"--allow-test-host", "127.0.0.1:18089"}, &stderr); ok || !errors.Is(err, errUsage) {
			t.Fatalf("parseServeArgs = (%v, %v), want errUsage", ok, err)
		}
	})
	t.Run("worker", func(t *testing.T) {
		var stderr bytes.Buffer
		if _, ok, err := parseWorkerArgs([]string{"--allow-test-host", "127.0.0.1:18089"}, &stderr); ok || !errors.Is(err, errUsage) {
			t.Fatalf("parseWorkerArgs = (%v, %v), want errUsage", ok, err)
		}
	})
	t.Run("usage omits allow-test-host", func(t *testing.T) {
		if strings.Contains(usageText, "allow-test-host") {
			t.Fatalf("production usageText unexpectedly mentions allow-test-host:\n%s", usageText)
		}
	})
}
