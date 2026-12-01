package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rahutchinson/paper-loop/internal/config"
	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/fakes"
	"github.com/rahutchinson/paper-loop/internal/flows"
)

func TestSplitGlobals(t *testing.T) {
	g, rest, err := splitGlobals([]string{"morning", "--dry-run", "--date", "2026-11-24", "--config=/x.toml"})
	if err != nil || !g.dryRun || g.config != "/x.toml" || strings.Join(rest, " ") != "morning --date 2026-11-24" {
		t.Fatalf("got %+v %v %v", g, rest, err)
	}
	g, rest, _ = splitGlobals([]string{"--config", "a.toml", "sync"})
	if g.config != "a.toml" || g.dryRun || len(rest) != 1 {
		t.Fatalf("got %+v %v", g, rest)
	}
	g, rest, _ = splitGlobals([]string{"sync", "--dry-run", "--real-claude"})
	if !g.dryRun || !g.realClaude || len(rest) != 1 {
		t.Fatalf("got %+v %v", g, rest)
	}
	if _, _, err := splitGlobals([]string{"sync", "--config"}); err == nil {
		t.Fatal("want error for --config without value")
	}
}

func TestRealClaudeNeedsDryRunAndKey(t *testing.T) {
	isolate(t)
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"--real-claude", "sync"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "only makes sense with --dry-run") {
		t.Fatalf("no dry-run: %d %s", code, errb.String())
	}
	errb.Reset()
	// With --dry-run it must not silently fall back to the stub: no key, no run.
	if code := run(context.Background(), []string{"--dry-run", "--real-claude", "sync"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "no Anthropic key") {
		t.Fatalf("no key: %d %s", code, errb.String())
	}
}

func TestUsageAndUnknown(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"help"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "selftest") {
		t.Fatalf("help: %d %s", code, out.String())
	}
	isolate(t)
	if code := run(context.Background(), []string{"bogus"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "unknown command") {
		t.Fatalf("bogus: %d %s", code, errb.String())
	}
}

// isolate points every config path into a temp dir and returns it.
func isolate(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PAPERLOOP_CONFIG", "")
	os.Unsetenv("PAPERLOOP_CONFIG")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("PAPERLOOP_BACKEND_KIND", "local")
	t.Setenv("PAPERLOOP_BACKEND_LOCAL_ROOT", filepath.Join(dir, "tablet"))
	t.Setenv("PAPERLOOP_STATE_PATH", filepath.Join(dir, "state.json"))
	t.Setenv("PAPERLOOP_WORK_DIR", filepath.Join(dir, "work"))
	t.Setenv("PAPERLOOP_CAD_FINISHED_DIR", filepath.Join(dir, "finished"))
	t.Setenv("PAPERLOOP_CLAUDE_API_KEY_FILE", filepath.Join(dir, "nokey"))
	wd, _ := os.Getwd()
	os.Chdir(dir) // no ./paperloop.toml
	t.Cleanup(func() { os.Chdir(wd) })
	return dir
}

func TestSyncNeedsKeyUnlessDryRun(t *testing.T) {
	isolate(t)
	integ := fakes.New()
	defer integ.Close()
	t.Setenv("PAPERLOOP_INTEGRATION_URL", integ.URL)
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"sync"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "--dry-run") {
		t.Fatalf("sync without key: %d %s", code, errb.String())
	}
	out.Reset()
	if code := run(context.Background(), []string{"sync", "--dry-run"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "sketch:") {
		t.Fatalf("dry sync: %d %s %s", code, out.String(), errb.String())
	}
}

func TestWatcherHandler(t *testing.T) {
	w := newWatcher()
	w.backend = "local"
	srv := httptest.NewServer(w.handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/hook/sync", "application/json", strings.NewReader(`{"any":"thing"}`))
	if err != nil || resp.StatusCode != http.StatusAccepted {
		t.Fatalf("hook: %v %v", err, resp)
	}
	var body map[string]any
	json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if body["queued"] != true {
		t.Fatalf("first hook not queued: %v", body)
	}
	resp, _ = http.Post(srv.URL+"/hook", "text/plain", nil)
	json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if body["coalesced"] != true {
		t.Fatalf("second hook should coalesce: %v", body)
	}
	if resp, _ := http.Get(srv.URL + "/hook"); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /hook = %d", resp.StatusCode)
	}
	resp, _ = http.Get(srv.URL + "/healthz")
	var hz map[string]any
	json.NewDecoder(resp.Body).Decode(&hz)
	resp.Body.Close()
	if hz["ok"] != true || hz["hooks"].(float64) != 2 || hz["backend"] != "local" {
		t.Fatalf("healthz = %v", hz)
	}
}

func TestWatcherLoop(t *testing.T) {
	w := newWatcher()
	w.debounce = 10 * time.Millisecond
	var passes atomic.Int32
	w.sync = func(context.Context) ([]flows.Summary, error) {
		n := passes.Add(1)
		if n == 2 {
			return []flows.Summary{{Flow: "sketch", Errors: []error{errors.New("boom")}}}, nil
		}
		return nil, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.loop(ctx); close(done) }()

	waitFor(t, func() bool { return passes.Load() == 1 }) // startup pass
	w.kick("hook /hook")
	w.kick("hook /hook") // coalesced
	waitFor(t, func() bool { return passes.Load() == 2 })
	// The pass records its error just after sync returns.
	waitFor(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return strings.Contains(w.lastErr, "boom")
	})
	cancel()
	<-done
	if passes.Load() != 2 {
		t.Fatalf("passes = %d, want 2 (kicks coalesce)", passes.Load())
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type fakeProbe struct{ listErr error }

func (fakeProbe) Version(context.Context) (string, error) { return "v0.0.35", nil }
func (p fakeProbe) List(context.Context, string) ([]core.Doc, error) {
	return nil, p.listErr
}

func TestDoctor(t *testing.T) {
	dir := isolate(t)
	integ := fakes.New()
	t.Setenv("PAPERLOOP_INTEGRATION_URL", integ.URL)
	integ.Close() // unreachable
	t.Setenv("PAPERLOOP_BACKEND_KIND", "rmapi")
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	env := doctorEnv{
		lookPath: func(name string) (string, error) {
			if name == "pdftoppm" {
				return "", errors.New("not found")
			}
			return "/usr/bin/" + name, nil
		},
		rmapi: func(config.Config) rmapiProbe {
			return fakeProbe{listErr: errors.New("failed to build documents tree: unauthorized")}
		},
		timeout: time.Second,
	}
	checks := doctor(context.Background(), cfg, env)
	status := map[string]check{}
	for _, c := range checks {
		status[c.name] = c
	}
	for name, want := range map[string]string{"rmapi": "FAIL", "pdftoppm": "FAIL", "anthropic key": "FAIL", "integration": "FAIL", "state": "ok", "finished parts": "ok"} {
		if status[name].status != want {
			t.Errorf("%s = %+v, want %s", name, status[name], want)
		}
	}
	if !strings.Contains(status["rmapi"].fix, "pair it once") || !strings.Contains(status["pdftoppm"].fix, "poppler-utils") {
		t.Errorf("fixes not actionable: %+v", status)
	}
	var out bytes.Buffer
	if code := printChecks(&out, checks); code != 1 || !strings.Contains(out.String(), "fix:") {
		t.Fatalf("printChecks = %d\n%s", code, out.String())
	}

	// Authed rmapi and a key file: those turn ok.
	os.WriteFile(filepath.Join(dir, "nokey"), []byte("sk-test\n"), 0o600)
	env.rmapi = func(config.Config) rmapiProbe { return fakeProbe{} }
	for _, c := range doctor(context.Background(), cfg, env) {
		if (c.name == "rmapi" || c.name == "anthropic key") && c.status != "ok" {
			t.Errorf("%s = %+v", c.name, c)
		}
	}
}

func TestTemplateCommand(t *testing.T) {
	dir := isolate(t)
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"template"}, &out, &errb); code != 0 {
		t.Fatalf("template: %d %s %s", code, out.String(), errb.String())
	}
	local := filepath.Join(dir, "work", "New sketch template.pdf")
	if !strings.Contains(out.String(), local) {
		t.Fatalf("want path printed, got %s", out.String())
	}
	if b, err := os.ReadFile(local); err != nil || !bytes.HasPrefix(b, []byte("%PDF")) {
		t.Fatalf("template pdf: %v", err)
	}
	pushed := filepath.Join(dir, "tablet", "Sketches", "Templates", "New sketch template.pdf")
	if _, err := os.Stat(pushed); !os.IsNotExist(err) {
		t.Fatal("uploaded without --push")
	}
	out.Reset()
	if code := run(context.Background(), []string{"--dry-run", "template", "--push"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "[dry-run] upload") {
		t.Fatalf("dry push: %d %s %s", code, out.String(), errb.String())
	}
	if _, err := os.Stat(pushed); !os.IsNotExist(err) {
		t.Fatal("dry run uploaded")
	}
	if code := run(context.Background(), []string{"template", "--push"}, &out, &errb); code != 0 {
		t.Fatalf("push: %d %s %s", code, out.String(), errb.String())
	}
	if _, err := os.Stat(pushed); err != nil {
		t.Fatal(err)
	}
	if code := run(context.Background(), []string{"template", "extra"}, &out, &errb); code != 2 {
		t.Fatalf("extra args exit %d", code)
	}
}
