//go:build !windows

package updater

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProcdInstanceOwnership(t *testing.T) {
	const instance = `"instance1":{"running":true,"pid":123,"command":["` + supervisorPath + `","update-supervisor"],"term_timeout":20}`
	const valid = `{"viorka-agent":{"instances":{` + instance + `}}}`
	if !matchesProcdInstance([]byte(valid), 123) {
		t.Fatal("managed procd instance missed")
	}
	for name, data := range map[string]string{
		"no instance":        `{"viorka-agent":{"instances":{}}}`,
		"incomplete":         valid[:len(valid)-1],
		"another service":    strings.Replace(valid, "viorka-agent", "foreign", 1),
		"multiple instances": fmt.Sprintf(`{"viorka-agent":{"instances":{%s,%s}}}`, instance, strings.Replace(instance, "instance1", "second", 1)),
		"dead":               strings.Replace(valid, "true", "false", 1),
		"other PID":          strings.Replace(valid, "123", "987", 1),
		"other supervisor":   strings.Replace(valid, supervisorPath, "/tmp/viorka-agent-supervisor", 1),
		"extra argument":     strings.Replace(valid, `"update-supervisor"`, `"update-supervisor","--supported"`, 1),
		"legacy":             strings.Replace(valid, supervisorPath+`","update-supervisor`, installDir+`/viorka-agent","run","--config","`+installDir+`/agent.json`, 1),
	} {
		if matchesProcdInstance([]byte(data), 123) {
			t.Errorf("trusted %s", name)
		}
	}
}

func TestProcdCopyFallback(t *testing.T) {
	dir := t.TempDir()
	active := filepath.Join(dir, "viorka-agent")
	backup := active + ".previous"
	const contents = "known good Agent"
	if err := os.WriteFile(active, []byte(contents), 0700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(active)
	if err != nil {
		t.Fatal(err)
	}
	if err := copyProcdBinary(active, backup, info, true); err != nil {
		t.Fatal(err)
	}
	prev, err := os.Stat(backup)
	if err != nil || os.SameFile(info, prev) || prev.Mode().Perm() != 0700 {
		t.Fatalf("not an independent executable backup: %v, %v", prev, err)
	}
	if err := os.WriteFile(active, []byte("broken"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := copyProcdBinary(backup, active, prev, false); !errors.Is(err, os.ErrExist) {
		t.Fatalf("overwrote a live path: %v", err)
	}
	tmp := active + ".link"
	if err := copyProcdBinary(active, tmp, prev, false); err == nil {
		t.Fatal("accepted a different source inode")
	}
	if err := copyProcdBinary(backup, tmp, prev, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, active); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{active, backup} {
		if data, err := os.ReadFile(path); err != nil || string(data) != contents {
			t.Fatalf("lost the original Agent: %s, %v", path, err)
		}
	}
}

func TestDownloadRespectsAvailableSpace(t *testing.T) {
	for _, length := range []int64{1024, -1} {
		client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, ContentLength: length, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", 1024)))}, nil
		})}
		var out strings.Builder
		err := download(t.Context(), client, "https://example.com/asset", 64, &out)
		if !errors.Is(err, errAssetTooLarge) || length >= 0 && out.Len() != 0 || out.Len() > 65 {
			t.Fatalf("length %d wrote %d bytes, err %v", length, out.Len(), err)
		}
	}
}
