package flows

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rahutchinson/paper-loop/internal/catalog"
	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/fakes"
)

// countingBackend counts downloads per doc and can fail them.
type countingBackend struct {
	core.Backend
	mu   sync.Mutex
	n    map[string]int
	fail error
}

func (b *countingBackend) Download(ctx context.Context, doc core.Doc, dir string) (string, error) {
	b.mu.Lock()
	b.n[doc.Name]++
	fail := b.fail
	b.mu.Unlock()
	if fail != nil {
		return "", fail
	}
	return b.Backend.Download(ctx, doc, dir)
}

// Upload is dropped: these tests are about what gets downloaded, and a
// rev sheet landing in the folder would be one more document to count.
func (b *countingBackend) Upload(context.Context, string, string) error { return nil }

func (b *countingBackend) total() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := 0
	for _, v := range b.n {
		t += v
	}
	return t
}

func catalogRig(t *testing.T) (*rig, *countingBackend, *catalog.DB) {
	t.Helper()
	r := newRig(t)
	cat, err := catalog.Open(filepath.Join(r.root, "docs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cat.Close() })
	cat.SetClock(r.deps.Clock)
	cb := &countingBackend{Backend: r.be, n: map[string]int{}}
	r.deps.Backend, r.deps.Catalog = cb, cat
	r.rebuild(func(d *Deps) {})
	return r, cb, cat
}

func TestCatalogDownloadsOnlyChangedDocs(t *testing.T) {
	r, cb, cat := catalogRig(t)
	ctx := context.Background()
	r.notebook("Sketches", "Notes", "n1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("checkbox")}}, nil)
	r.notebook("Sketches", "Other", "n2", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)

	must(t)(r.f.Sketch(ctx))
	if cb.total() != 2 {
		t.Fatalf("first pass downloads = %v", cb.n)
	}
	posts := len(r.integ.Posts())
	for i := 0; i < 3; i++ {
		s := must(t)(r.f.Sketch(ctx))
		if s.Unchanged != 2 {
			t.Fatalf("pass %d = %+v", i, s)
		}
	}
	if cb.total() != 2 {
		t.Fatalf("unchanged docs downloaded again: %v", cb.n)
	}

	// Resync re-reads the doc once, without duplicate events.
	if n, err := cat.Resync(ctx, "Notes"); err != nil || n != 1 {
		t.Fatalf("resync = %d, %v", n, err)
	}
	must(t)(r.f.Sketch(ctx))
	must(t)(r.f.Sketch(ctx))
	if cb.n["Notes"] != 2 || cb.n["Other"] != 1 {
		t.Fatalf("after resync downloads = %v", cb.n)
	}
	if got := len(r.integ.Posts()); got != posts {
		t.Fatalf("resync re-posted: %d -> %d", posts, got)
	}

	// An ignored doc is not downloaded even when it changes.
	if n, _ := cat.Ignore(ctx, "Other"); n != 1 {
		t.Fatal("ignore matched nothing")
	}
	fakes.SetPage(filepath.Join(r.folder("Sketches"), "Other"), "n2", "a", fakes.RM("checkbox"))
	touch(t, filepath.Join(r.folder("Sketches"), "Other"), time.Hour)
	must(t)(r.f.Sketch(ctx))
	if cb.n["Other"] != 1 {
		t.Fatalf("ignored doc downloaded: %v", cb.n)
	}

	rows, _ := cat.List(ctx)
	if len(rows) != 2 || rows[0].Name != "Notes" || rows[0].Downloads != 2 || rows[1].Status != catalog.Ignored {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestCatalogCapsDownloadsPerPass(t *testing.T) {
	r, cb, _ := catalogRig(t)
	r.rebuild(func(d *Deps) { d.MaxDownloads = 2 })
	for _, n := range []string{"A", "B", "C"} {
		r.notebook("Sketches", n, "id-"+n, []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	}
	s := must(t)(r.f.Sketch(context.Background()))
	if cb.total() != 2 || s.Deferred != 1 {
		t.Fatalf("pass 1: downloads %v, %+v", cb.n, s)
	}
	if len(r.integ.PostsOfKind("alert")) != 1 {
		t.Fatalf("cap alert not posted once: %+v", r.integ.Posts())
	}
	must(t)(r.f.Sketch(context.Background()))
	if cb.total() != 3 {
		t.Fatalf("pass 2: downloads %v", cb.n)
	}
}

func TestCatalogKeepsRetryAcrossRestart(t *testing.T) {
	r, cb, _ := catalogRig(t)
	r.deps.RetryBackoff = time.Hour
	r.rebuild(func(d *Deps) {})
	r.notebook("Sketches", "Bracket", "d1", []fakes.NotebookPage{{ID: "p1", RM: fakes.RM("checkbox")}}, nil)
	cb.fail = errors.New("download: 401 Unauthorized")
	s, _ := r.f.Sketch(context.Background())
	if len(s.Errors) != 1 || cb.total() != 1 {
		t.Fatalf("pass 1: %+v %v", s, cb.n)
	}
	// A new process (service restart) still waits out the retry.
	r.rebuild(func(d *Deps) {})
	s = must(t)(r.f.Sketch(context.Background()))
	if s.Deferred != 1 || cb.total() != 1 {
		t.Fatalf("after restart: %+v %v", s, cb.n)
	}
}

func TestCatalogMarksMovedDocsGone(t *testing.T) {
	r, _, cat := catalogRig(t)
	ctx := context.Background()
	dir := r.notebook("Sketches", "Notes", "n1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	must(t)(r.f.Sketch(ctx))
	if err := r.be.Move(ctx, core.Doc{ID: "Sketches/Notes", Name: "Notes", Folder: core.FolderSketches}, "/Archive"); err != nil {
		t.Fatal(err)
	}
	_ = dir
	must(t)(r.f.Sketch(ctx))
	rows, _ := cat.List(ctx)
	if len(rows) != 1 || rows[0].Status != catalog.Gone {
		t.Fatalf("rows = %+v", rows)
	}
}
