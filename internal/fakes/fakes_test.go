package fakes

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/render"
	"github.com/rahutchinson/paper-loop/internal/sources"
)

// The fake must speak the same dialect the real client expects.
func TestFakeWithRealClient(t *testing.T) {
	h := New()
	defer h.Close()
	c := sources.NewWebhook(h.URL, "tok")
	ctx := context.Background()
	if _, err := c.Send(ctx, core.Event{Type: core.EventAlert, Title: "json", Tags: []string{"a", "b"}, Quiet: true}); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "part.step")
	os.WriteFile(f, []byte("ISO-10303-21;"), 0o644)
	link, err := c.Send(ctx, core.Event{Type: core.EventReady, Title: "multi", Files: []string{f}, Tags: []string{"a", "b"}})
	if err != nil || link == "" {
		t.Fatal(err)
	}
	ps := h.Posts()
	if len(ps) != 2 || !ps[0].Quiet || len(ps[0].Tags) != 2 || len(ps[1].Files) != 1 || ps[1].Files[0].Name != "part.step" || len(ps[1].Tags) != 2 {
		t.Fatalf("posts = %+v", ps)
	}
	h.FailPost = true
	_, err = c.Send(ctx, core.Event{Type: core.EventAlert, Title: "x"})
	var he *sources.HTTPError
	if !errors.As(err, &he) || !he.Temporary() {
		t.Fatalf("want temporary failure, got %v", err)
	}
	h.Reset()
	if len(h.Posts()) != 0 {
		t.Fatal("reset")
	}
}

func TestLogIntegration(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "events.jsonl")
	l := &sources.Log{Path: p}
	ctx := context.Background()
	for _, title := range []string{"a", "b"} {
		if _, err := l.Send(ctx, core.Event{Type: core.EventReady, Title: title}); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(p)
	if n := strings.Count(string(b), "\n"); n != 2 || !strings.Contains(string(b), `"type":"ready","title":"b"`) {
		t.Fatalf("log = %s", b)
	}
}

func TestWriteNotebook(t *testing.T) {
	dir := t.TempDir()
	doc, err := WriteNotebook(dir, "Notes", "id1", []NotebookPage{{ID: "a", RM: RM("checkbox")}, {ID: "b"}}, []byte("%PDF-1.4"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"id1.content", "id1.metadata", "id1.pdf", "id1/a.rm"} {
		if _, err := os.Stat(filepath.Join(doc, p)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(doc, "id1", "b.rm")); !os.IsNotExist(err) {
		t.Fatal("blank page must have no .rm")
	}
	if err := SetPage(doc, "id1", "b", RM("line")); err != nil {
		t.Fatal(err)
	}
	h, _ := render.HashFile(filepath.Join(doc, "id1", "b.rm"))
	if h == render.EmptyHash {
		t.Fatal("hash")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("RM of unknown fixture should panic")
		}
	}()
	RM("nope")
}
