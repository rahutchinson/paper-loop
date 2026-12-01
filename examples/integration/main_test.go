package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/sources"
)

// The example must speak the contract the real client uses.
func TestExampleWithRealClient(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the example")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "integration")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	parts := filepath.Join(dir, "parts")
	cmd := exec.Command(bin, "-listen", "127.0.0.1:39417", "-dir", parts, "-token", "t0k")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	c := sources.NewWebhook("http://127.0.0.1:39417", "t0k")
	ctx := context.Background()
	var err error
	for i := 0; i < 50; i++ {
		if _, err = c.Send(ctx, core.Event{Type: core.EventAlert, Title: "hello"}); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "bracket_rev_A.step")
	os.WriteFile(f, []byte("ISO-10303-21;"), 0o644)
	if _, err := c.Send(ctx, core.Event{Type: core.EventReady, Title: "Bracket rev A ready", Files: []string{f}}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(parts, "Bracket rev A ready", "bracket_rev_A.step"))
	if err != nil || string(b) != "ISO-10303-21;" {
		t.Fatalf("attachment not saved: %q %v", b, err)
	}
	// A wrong token is refused.
	if _, err := sources.NewWebhook("http://127.0.0.1:39417", "nope").Send(ctx, core.Event{Type: core.EventAlert, Title: "x"}); err == nil {
		t.Fatal("bad token accepted")
	}
}
