package flows

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rahutchinson/paper-loop/internal/cad"
	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/fakes"
)

// Failed docs wait out a backoff before the next attempt.
func TestRetryBackoff(t *testing.T) {
	r := newRig(t)
	r.rebuild(func(d *Deps) { d.RetryBackoff = time.Minute })
	r.notebook("Sketches", "Notes", "n1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("checkbox")}}, nil)
	r.stub.Err = errors.New("boom")
	s, _ := r.f.Sketch(context.Background())
	if len(s.Errors) != 1 {
		t.Fatalf("pass 1: %+v", s)
	}
	s, _ = r.f.Sketch(context.Background())
	if s.Deferred != 1 || len(r.stub.Calls()) != 1 || !strings.Contains(s.String(), "deferred") {
		t.Fatalf("pass 2 not deferred: %+v", s)
	}
	r.now = r.now.Add(61 * time.Second)
	s, _ = r.f.Sketch(context.Background())
	if len(s.Errors) != 1 || len(r.stub.Calls()) != 2 {
		t.Fatalf("pass 3: %+v", s)
	}
	// Second failure doubles the wait.
	r.now = r.now.Add(61 * time.Second)
	if s, _ = r.f.Sketch(context.Background()); s.Deferred != 1 {
		t.Fatalf("pass 4 should still be deferred: %+v", s)
	}
}

// setupCAD fails like a missing uv / service restart: not the script's fault.
type setupCAD struct{ calls int }

func (c *setupCAD) Run(context.Context, string, string) (*cad.Result, error) {
	c.calls++
	res := &cad.Result{}
	return res, &cad.RunError{Stage: cad.StageSetup, Err: errors.New("uv not found"), Result: res}
}

func TestSketchInfraFailureIsNotFinal(t *testing.T) {
	r := newRig(t)
	sc := &setupCAD{}
	r.rebuild(func(d *Deps) { d.CAD = sc; d.MaxAttempts = 5 })
	r.notebook("Sketches", "Bracket", "s1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	for i := 0; i < 2; i++ {
		s, _ := r.f.Sketch(context.Background())
		if len(s.Errors) != 1 {
			t.Fatalf("pass %d: %+v", i, s)
		}
	}
	if sc.calls != 2 {
		t.Fatalf("cad calls = %d (doc given up?)", sc.calls)
	}
	if n := len(r.stub.Calls()); n != 1 {
		t.Fatalf("claude ReadSketch calls = %d, want 1 (cached)", n)
	}
	// uv is back: the same reading is built.
	r.rebuild(func(d *Deps) { d.MaxAttempts = 5 })
	must(t)(r.f.Sketch(context.Background()))
	if _, err := os.Stat(filepath.Join(r.folder("Sketches"), "Bracket rev A.pdf")); err != nil {
		t.Fatal(err)
	}
}

// slashBackend reports a tablet name containing "/".
type slashBackend struct{ core.Backend }

func (b slashBackend) List(ctx context.Context, folder string) ([]core.Doc, error) {
	docs, err := b.Backend.List(ctx, folder)
	for i := range docs {
		if docs[i].Name == "Shelf bracket 3-8in" {
			docs[i].Name = "Shelf bracket 3/8in"
		}
	}
	return docs, err
}

func TestSketchNameWithSlash(t *testing.T) {
	r := newRig(t)
	r.rebuild(func(d *Deps) { d.Backend = slashBackend{r.be} })
	dir := r.notebook("Sketches", "Shelf bracket 3-8in", "s1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	must(t)(r.f.Sketch(context.Background()))
	if _, err := os.Stat(filepath.Join(r.folder("Sketches"), "Shelf bracket 3 8in rev A.pdf")); err != nil {
		ents, _ := os.ReadDir(r.folder("Sketches"))
		t.Fatalf("%v; folder: %v", err, ents)
	}
	fakes.SetPage(dir, "s1", "a", fakes.RM("checkbox"))
	touch(t, dir, time.Minute)
	must(t)(r.f.Sketch(context.Background()))
	if _, err := os.Stat(filepath.Join(r.folder("Sketches"), "Shelf bracket 3 8in rev B.pdf")); err != nil {
		t.Fatal(err)
	}
}

// Backends whose Modified cannot tell edits apart (zero, or minute
// resolution from legacy rmapi "ls -l") are keyed by page content.
func TestCoarseModifiedStillSeesEdits(t *testing.T) {
	r := newRig(t)
	dir := r.notebook("Sketches", "Bracket", "n1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("checkbox")}}, nil)
	minute := time.Date(2026, 11, 23, 9, 14, 0, 0, r.date.Location())
	set := func() {
		filepath.WalkDir(dir, func(p string, _ os.DirEntry, err error) error {
			os.Chtimes(p, minute, minute)
			return nil
		})
	}
	set()
	must(t)(r.f.Sketch(context.Background()))
	fakes.SetPage(dir, "n1", "a", fakes.RM("line"))
	set()
	must(t)(r.f.Sketch(context.Background()))
	if n := len(r.stub.Calls()); n != 2 {
		t.Fatalf("edit in the same minute not processed: %d calls", n)
	}
	n := len(r.stub.Calls())
	must(t)(r.f.Sketch(context.Background()))
	if len(r.stub.Calls()) != n {
		t.Fatalf("third pass read the sketch again")
	}
}
