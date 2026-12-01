// Package selftest runs the sketch loop end to end against a throwaway
// local backend, the deterministic vision stub, and a fake integration
// webhook, with the real renderer (rmscene via uv), the real PDF builder
// and the real build123d CAD runner. Nothing leaves the machine.
package selftest

import (
	"context"
	"fmt"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rahutchinson/paper-loop/internal/backend"
	"github.com/rahutchinson/paper-loop/internal/cad"
	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/fakes"
	"github.com/rahutchinson/paper-loop/internal/flows"
	"github.com/rahutchinson/paper-loop/internal/render"
	"github.com/rahutchinson/paper-loop/internal/sources"
	"github.com/rahutchinson/paper-loop/internal/state"
	"github.com/rahutchinson/paper-loop/internal/vision"
)

// Options tune a self-test run.
type Options struct {
	Dir        string        // working dir; "" = a temp dir removed afterwards
	Keep       bool          // keep the temp dir for inspection
	CADTimeout time.Duration // default 10m (a cold uv cache downloads OCP)
	Only       []string      // run only these steps (names as printed)
	Renderer   core.Renderer // default render.New()
	CAD        flows.CADRunner
}

// Result is one step's outcome.
type Result struct {
	Name     string
	Err      error
	Detail   string
	Duration time.Duration
}

// flakySketch breaks the first build123d script so the CAD retry path (stderr
// fed back to Claude) runs for real; ReviseSketch returns the canned script.
// It also checks, while the render scratch dir still exists, that every page
// handed to Claude is a real PNG.
type flakySketch struct {
	*vision.Stub
	mu     sync.Mutex
	pngErr error
}

func (v *flakySketch) lastPNGErr() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.pngErr
}

func (v *flakySketch) ReadSketch(ctx context.Context, pages []core.Page) (core.SketchResult, error) {
	v.mu.Lock()
	v.pngErr = checkPNGs(pages)
	v.mu.Unlock()
	sr, err := v.Stub.ReadSketch(ctx, pages)
	sr.Build123d = "import sys\nprint('selftest: deliberately broken first script', file=sys.stderr)\nsys.exit(3)\n"
	return sr, err
}

type env struct {
	dir   string
	be    *backend.Local
	integ *fakes.Integration
	stub  *vision.Stub
	vis   *flakySketch
	f     *flows.Flows
	logs  *strings.Builder
}

func (e *env) folder(name string) string { return filepath.Join(e.be.Root(), name) }

// Run runs the self-test, printing PASS/FAIL per step to out. It returns
// every result; the run passed when none has an Err.
func Run(ctx context.Context, out io.Writer, opt Options) []Result {
	dir := opt.Dir
	if dir == "" {
		d, err := os.MkdirTemp("", "paperloop-selftest-")
		if err != nil {
			return []Result{{Name: "setup", Err: err}}
		}
		dir = d
		if !opt.Keep {
			defer os.RemoveAll(dir)
		}
	}
	if opt.Keep {
		fmt.Fprintf(out, "selftest dir: %s\n", dir)
	}
	e, err := setup(dir, opt)
	if err != nil {
		return []Result{{Name: "setup", Err: err}}
	}
	defer e.integ.Close()

	steps := []struct {
		name string
		fn   func(context.Context, *env) (string, error)
	}{
		{"sketch", testSketch},
		{"revision", testRevision},
		{"final", testFinal},
		{"alerts", testAlerts},
		{"dry-run", testDryRun},
	}
	var results []Result
	for _, s := range steps {
		if len(opt.Only) > 0 && !contains(opt.Only, s.name) {
			continue
		}
		start := time.Now()
		detail, err := s.fn(ctx, e)
		r := Result{Name: s.name, Err: err, Detail: detail, Duration: time.Since(start)}
		results = append(results, r)
		if err != nil {
			fmt.Fprintf(out, "FAIL %-13s %6.1fs  %v\n", s.name, r.Duration.Seconds(), err)
			if l := strings.TrimSpace(e.logs.String()); l != "" {
				fmt.Fprintf(out, "     log:\n       %s\n", strings.ReplaceAll(l, "\n", "\n       "))
			}
		} else {
			fmt.Fprintf(out, "PASS %-13s %6.1fs  %s\n", s.name, r.Duration.Seconds(), detail)
		}
		e.logs.Reset()
	}
	return results
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func setup(dir string, opt Options) (*env, error) {
	e := &env{dir: dir, integ: fakes.New(), logs: &strings.Builder{}}
	var err error
	if e.be, err = backend.NewLocal(filepath.Join(dir, "tablet")); err != nil {
		return nil, err
	}
	st, err := state.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		return nil, err
	}
	e.stub = &vision.Stub{}
	e.vis = &flakySketch{Stub: e.stub}
	rend := opt.Renderer
	if rend == nil {
		rend = render.New()
	}
	runner := opt.CAD
	if runner == nil {
		t := opt.CADTimeout
		if t <= 0 {
			t = 10 * time.Minute
		}
		runner = cad.New(cad.Config{Timeout: t, WorkRoot: dir})
	}
	e.f, err = flows.New(flows.Deps{
		Backend: e.be, Renderer: rend, Vision: e.vis,
		Integration: sources.NewWebhook(e.integ.URL, ""),
		State:       st, CAD: runner, WorkDir: filepath.Join(dir, "work"),
		FinishedDir:  filepath.Join(dir, "finished"),
		Logf:         func(f string, a ...any) { fmt.Fprintf(e.logs, f+"\n", a...) },
		RetryBackoff: -1, PassLock: st,
	})
	if err != nil {
		return nil, err
	}
	return e, nil
}

func ok(s flows.Summary, err error) error {
	if err != nil {
		return err
	}
	return s.Err()
}

func isPDF(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(string(b), "%PDF-") {
		return fmt.Errorf("%s is not a PDF", path)
	}
	return nil
}

// checkPNGs verifies each page is a decodable PNG with some ink on it.
func checkPNGs(pages []core.Page) error {
	for _, p := range pages {
		f, err := os.Open(p.PNG)
		if err != nil {
			return fmt.Errorf("page %d png: %w", p.Index, err)
		}
		img, err := png.Decode(f)
		f.Close()
		if err != nil {
			return fmt.Errorf("page %d png: %w", p.Index, err)
		}
		b := img.Bounds()
		dark := 0
		for y := b.Min.Y; y < b.Max.Y; y += 2 {
			for x := b.Min.X; x < b.Max.X; x += 2 {
				r, g, bl, _ := img.At(x, y).RGBA()
				if (r+g+bl)/3 < 0x6000 {
					dark++
				}
			}
		}
		if dark == 0 {
			return fmt.Errorf("page %d png %dx%d has no ink", p.Index, b.Dx(), b.Dy())
		}
	}
	return nil
}

func bump(dir string, after time.Duration) {
	ts := time.Now().Add(after)
	filepath.Walk(dir, func(p string, _ os.FileInfo, err error) error {
		if err == nil {
			os.Chtimes(p, ts, ts)
		}
		return nil
	})
}

func testSketch(ctx context.Context, e *env) (string, error) {
	if _, err := fakes.WriteNotebook(e.folder("Sketches"), "Shelf bracket", "sketch-doc", []fakes.NotebookPage{{ID: "s1", RM: fakes.RM("line")}}, nil); err != nil {
		return "", err
	}
	posts := len(e.integ.Posts())
	s, err := e.f.Sketch(ctx)
	if err := ok(s, err); err != nil {
		return "", err
	}
	var methods []string
	for _, c := range e.stub.Calls() {
		methods = append(methods, c.Method)
	}
	if strings.Join(methods, ",") != "ReadSketch,ReviseSketch" {
		return "", fmt.Errorf("CAD retry did not go back to Claude: %v", methods)
	}
	if err := e.vis.lastPNGErr(); err != nil {
		return "", err
	}
	sheet := filepath.Join(e.folder("Sketches"), "Shelf bracket rev A.pdf")
	if err := isPDF(sheet); err != nil {
		return "", err
	}
	// The rev record keeps the sheet's printed text; the real runner's extra
	// views (drawn from the STEP) make page 2.
	rec, err := os.ReadFile(filepath.Join(e.dir, "work", "sketch", "out", "Shelf bracket rev A.json"))
	if err != nil {
		return "", err
	}
	if !strings.Contains(string(rec), `- Front view\n- Top view\n- Right view\n- Iso (opposite corner) view`) {
		return "", fmt.Errorf("rev A sheet has no 'More views' page from the real CAD views:\n%s", rec)
	}
	var ready *fakes.Post
	for _, p := range e.integ.Posts()[posts:] {
		if p.Type == "ready" {
			p := p
			ready = &p
		}
	}
	if ready == nil {
		return "", fmt.Errorf("no ready event")
	}
	var step *fakes.File
	for _, f := range ready.Files {
		if strings.HasSuffix(f.Name, ".step") {
			f := f
			step = &f
		}
	}
	if step == nil || step.Size < 1000 {
		return "", fmt.Errorf("ready post has no real STEP attached: %+v", ready.Files)
	}
	s, err = e.f.Sketch(ctx)
	if err := ok(s, err); err != nil || s.Unchanged != 1 {
		return "", fmt.Errorf("second pass not a no-op: %+v %v", s, err)
	}
	return fmt.Sprintf("broken script -> stderr fed back -> fixed; STEP %d B attached to %q; drawing at /Sketches/Shelf bracket rev A", step.Size, ready.Title), nil
}

// markUp turns the uploaded "<name>.pdf" drawing into what the tablet
// holds after the designer wrote on it: the PDF plus a page of strokes.
func (e *env) markUp(name, id string, after time.Duration) error {
	path := filepath.Join(e.folder("Sketches"), name+".pdf")
	sheet, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("%s was not uploaded (run the earlier steps too): %w", name, err)
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	dir, err := fakes.WriteNotebook(e.folder("Sketches"), name, id, []fakes.NotebookPage{{ID: "p0", RM: fakes.RM("checkbox")}}, sheet)
	if err != nil {
		return err
	}
	bump(dir, after)
	return nil
}

func testRevision(ctx context.Context, e *env) (string, error) {
	if err := e.markUp("Shelf bracket rev A", "rev-a", time.Minute); err != nil {
		return "", err
	}
	s, err := e.f.Sketch(ctx)
	if err := ok(s, err); err != nil {
		return "", err
	}
	calls := e.stub.Calls()
	if last := calls[len(calls)-1]; last.Method != "ReviseFromMarkup" {
		return "", fmt.Errorf("markup on rev A was not read as a revision: last call %s", last.Method)
	}
	if err := isPDF(filepath.Join(e.folder("Sketches"), "Shelf bracket rev B.pdf")); err != nil {
		return "", err
	}
	ready := e.integ.PostsOfKind("ready")
	if len(ready) == 0 || ready[len(ready)-1].Title != "Shelf bracket rev B ready" {
		return "", fmt.Errorf("no ready event for rev B: %+v", ready)
	}
	n := len(calls)
	s, err = e.f.Sketch(ctx)
	if err := ok(s, err); err != nil || len(e.stub.Calls()) != n {
		return "", fmt.Errorf("second pass not a no-op: %+v %v", s, err)
	}
	return "ink on rev A -> Claude revises the script -> /Sketches/Shelf bracket rev B; rerun is a no-op", nil
}

func testFinal(ctx context.Context, e *env) (string, error) {
	if err := e.markUp("Shelf bracket rev B", "rev-b", 2*time.Minute); err != nil {
		return "", err
	}
	fin := vision.CannedSketch()
	fin.Final = true
	e.stub.Sketch = &fin
	defer func() { e.stub.Sketch = nil }()
	s, err := e.f.Sketch(ctx)
	if err := ok(s, err); err != nil {
		return "", err
	}
	if docs, _ := e.be.List(ctx, core.FolderSketches); len(docs) != 0 {
		return "", fmt.Errorf("/Sketches not cleared after FINAL: %+v", docs)
	}
	steps, _ := filepath.Glob(filepath.Join(e.dir, "finished", "*", "*.step"))
	if len(steps) != 1 {
		return "", fmt.Errorf("want one STEP in the finished folder, got %v", steps)
	}
	rel, _ := filepath.Rel(e.dir, steps[0])
	return fmt.Sprintf("FINAL ticked on rev B -> no new rev; part filed at %s, revisions archived", rel), nil
}

func testAlerts(ctx context.Context, e *env) (string, error) {
	if _, err := fakes.WriteNotebook(e.folder("Sketches"), "Broken", "broken-doc", []fakes.NotebookPage{{ID: "b1", RM: fakes.RM("line")}}, nil); err != nil {
		return "", err
	}
	e.stub.Err = fmt.Errorf("selftest: simulated API outage")
	defer func() { e.stub.Err = nil }()
	alerts := len(e.integ.PostsOfKind("alert"))
	for i := 0; i < 2; i++ {
		s, err := e.f.Sketch(ctx)
		if err != nil {
			return "", err
		}
		if len(s.Errors) != 1 {
			return "", fmt.Errorf("pass %d: want 1 error, got %v", i+1, s.Errors)
		}
	}
	if got := len(e.integ.PostsOfKind("alert")) - alerts; got != 1 {
		return "", fmt.Errorf("want exactly one alert for two failing passes, got %d", got)
	}
	e.stub.Err = nil
	s, err := e.f.Sketch(ctx)
	if err := ok(s, err); err != nil || len(s.Docs) != 1 {
		return "", fmt.Errorf("did not recover once the API was back: %+v %v", s, err)
	}
	return "two failing passes -> one alert event; recovered on the next pass", nil
}

func testDryRun(ctx context.Context, e *env) (string, error) {
	var out strings.Builder
	st := &flows.OverlayState{Base: state.NewMemory()}
	dry := filepath.Join(e.dir, "dry")
	f, err := flows.New(flows.Deps{
		Backend:  &flows.DryBackend{Real: e.be, Dir: dry, Out: &out},
		Renderer: e.f.Deps().Renderer, Vision: vision.NewStub(),
		Integration: &flows.DryIntegration{Out: &out},
		State:       st, CAD: e.f.Deps().CAD, WorkDir: filepath.Join(e.dir, "work-dry"),
		Logf: e.f.Deps().Logf, DryRun: true,
	})
	if err != nil {
		return "", err
	}
	if _, err := fakes.WriteNotebook(e.folder("Sketches"), "Dry run part", "dry-doc", []fakes.NotebookPage{{ID: "d1", RM: fakes.RM("line")}}, nil); err != nil {
		return "", err
	}
	defer os.RemoveAll(filepath.Join(e.folder("Sketches"), "Dry run part"))
	posts := len(e.integ.Posts())
	if s, err := f.Sketch(ctx); ok(s, err) != nil {
		return "", ok(s, err)
	}
	if len(e.integ.Posts()) != posts {
		return "", fmt.Errorf("dry run sent events")
	}
	if _, err := os.Stat(filepath.Join(e.folder("Sketches"), "Dry run part rev A.pdf")); err == nil {
		return "", fmt.Errorf("dry run uploaded to the tablet")
	}
	o := out.String()
	for _, want := range []string{"[dry-run] upload", "[dry-run] event ready"} {
		if !strings.Contains(o, want) {
			return "", fmt.Errorf("dry-run output lacks %q:\n%s", want, o)
		}
	}
	return "a sketch read with printed events/uploads; nothing sent or uploaded", nil
}
