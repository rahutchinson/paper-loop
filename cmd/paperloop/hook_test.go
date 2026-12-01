package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The rmfakecloud trigger must poke the watcher only when .root.history
// grew: the path unit also fires on every root read (rmfakecloud's flock
// opens the file O_RDWR), and paperloop's own rmapi reads would otherwise
// re-trigger passes forever.
func TestRmfakecloudHookOnlyOnGrowth(t *testing.T) {
	script, err := filepath.Abs("../../deploy/rmfakecloud-hook.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	calls := filepath.Join(dir, "calls")
	os.WriteFile(filepath.Join(bin, "curl"), []byte("#!/bin/sh\necho \"$@\" >> "+calls+"\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "sleep"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	data := filepath.Join(dir, "data")
	hist := filepath.Join(data, "users", "alex", "sync", ".root.history")
	os.MkdirAll(filepath.Dir(hist), 0o755)

	run := func() {
		t.Helper()
		cmd := exec.Command("sh", script, "alex")
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "RMFAKECLOUD_DATA="+data,
			"PAPERLOOP_HOOK_STATE="+dir, "PAPERLOOP_HOOK_URL=http://x/hook/sync")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("hook: %v\n%s", err, out)
		}
	}
	count := func() int {
		b, _ := os.ReadFile(calls)
		return strings.Count(string(b), "hook/sync")
	}
	appendLine := func() {
		f, _ := os.OpenFile(hist, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		f.WriteString("2026-11-23T09:00:00Z abc\n")
		f.Close()
	}

	appendLine()
	run() // first commit seen
	if count() != 1 {
		t.Fatalf("calls = %d after a commit", count())
	}
	run() // a read: lock open/close, nothing written
	run()
	if count() != 1 {
		t.Fatalf("calls = %d after reads, want 1", count())
	}
	appendLine()
	run()
	if count() != 2 {
		t.Fatalf("calls = %d after a second commit", count())
	}
}
