package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEncodeApplySave(t *testing.T) {
	isolate(t)
	c := Default()
	if err := Apply(&c, map[string]any{
		"backend.kind":     "rmapi",
		"poll.interval":    "90s",
		"server.read_only": true,
		"claude.model":     `Quotes "and" back\slashes, <tags> & ünïcode`,
		"integration.url":  "http://localhost:9000",
	}); err != nil {
		t.Fatal(err)
	}
	if err := Apply(&c, map[string]any{"backend.nope": "x"}); err == nil {
		t.Fatal("unknown key accepted")
	}
	if err := Apply(&c, map[string]any{"poll.interval": "soon"}); err == nil {
		t.Fatal("bad duration accepted")
	}
	data := string(Encode(c))
	if strings.Contains(data, "[pdf]") || !strings.Contains(data, "interval = \"1m30s\"") || !strings.Contains(data, "read_only = true") {
		t.Fatalf("encode:\n%s", data)
	}
	path := filepath.Join(t.TempDir(), "sub", "paperloop.toml")
	if err := Save(path, c); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", st.Mode())
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Poll.Interval != 90*time.Second || got.Claude.Model != c.Claude.Model || !got.Server.ReadOnly {
		t.Fatalf("round trip: %+v", got)
	}
	// Invalid settings are not written.
	bad := c
	bad.PDF.Device = "a4"
	if err := Save(path, bad); err == nil || !strings.Contains(err.Error(), "pdf.device") {
		t.Fatalf("save bad = %v", err)
	}
}

func TestFieldsAndHelp(t *testing.T) {
	isolate(t)
	example, err := os.ReadFile(filepath.Join(repoRoot(t), "paperloop.example.toml"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PAPERLOOP_POLL_INTERVAL", "1m")
	file, _ := ParseFile([]byte("[poll]\ninterval = \"10m\"\n"))
	eff, err := Parse([]byte("[poll]\ninterval = \"10m\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	fs := Fields(file, eff, example)
	if len(fs) != len(EnvNames()) {
		t.Fatalf("%d fields, %d env names", len(fs), len(EnvNames()))
	}
	for _, f := range fs {
		if f.Help == "" {
			t.Errorf("no help for %s.%s", f.Section, f.Key)
		}
		if strings.Contains(f.Help, "env: PAPERLOOP") {
			t.Errorf("help keeps env note: %s", f.Help)
		}
		if f.Section == "poll" && (f.File != "10m" || f.Value != "1m" || !f.EnvSet || f.Default != "5m") {
			t.Errorf("poll field = %+v", f)
		}
		if f.Section == "backend" && f.Key == "kind" && len(f.Choices) != 2 {
			t.Errorf("kind choices = %v", f.Choices)
		}
	}
}
