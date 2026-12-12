//go:build darwin || freebsd

package probeinstall

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOwnedServiceTemplates(t *testing.T) {
	for _, template := range []string{rcScript, launchPlist} {
		path := filepath.Join(t.TempDir(), "service")
		s := unixService{path, template, 0755, func(context.Context, string, ...string) (string, error) {
			t.Fatal("foreign service executed")
			return "", nil
		}}
		if err := s.create(t.Context()); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.owned(); !ok || err != nil {
			t.Fatal(err)
		}
		if err := s.create(t.Context()); err == nil {
			t.Fatal("overwrote existing service")
		}
		if err := os.WriteFile(path, []byte(strings.Replace(template, "viorka-agent", "unknown-test", 1)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := s.stop(t.Context()); err == nil {
			t.Fatal("modified service accepted")
		}
		if err := s.remove(t.Context()); err == nil {
			t.Fatal("modified service removed")
		}
	}
}
