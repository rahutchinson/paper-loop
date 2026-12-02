package flows

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rahutchinson/paper-loop/internal/backend"
	"github.com/rahutchinson/paper-loop/internal/cad"
	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/fakes"
	"github.com/rahutchinson/paper-loop/internal/pdf"
	"github.com/rahutchinson/paper-loop/internal/sources"
	"github.com/rahutchinson/paper-loop/internal/state"
	"github.com/rahutchinson/paper-loop/internal/vision"
)

// fakeRenderer emits one page per .rm file (sorted by name) with the real
// renderer's hashing, without Python.
type fakeRenderer struct{}

func (fakeRenderer) Render(_ context.Context, downloaded string, doc core.Doc, outDir string) ([]core.Page, error) {
	var rms []string
	filepath.WalkDir(downloaded, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".rm") {
			rms = append(rms, p)
		}
		return nil
	})
	sort.Strings(rms)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}
	var pages []core.Page
	for i, rm := range rms {
		b, _ := os.ReadFile(rm)
		sum := sha256.Sum256(b)
		pngPath := filepath.Join(outDir, fmt.Sprintf("p%03d.png", i))
		os.WriteFile(pngPath, tinyPNG(), 0o644)
		pages = append(pages, core.Page{DocName: doc.Name, Index: i, PNG: pngPath, Hash: hex.EncodeToString(sum[:])})
	}
	return pages, nil
}

func tinyPNG() []byte {
	img := image.NewGray(image.Rect(0, 0, 8, 8))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	img.Set(3, 3, color.Black)
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

// fakeCAD returns results from fn, writing real files so attachments work.
type fakeCAD struct {
	calls   int
	scripts []string
	fail    func(call int) bool
}

func (c *fakeCAD) Run(_ context.Context, script, part string) (*cad.Result, error) {
	c.calls++
	c.scripts = append(c.scripts, script)
	dir, _ := os.MkdirTemp("", "fakecad-")
	res := &cad.Result{Dir: dir, Script: filepath.Join(dir, "part.py"), OutDir: dir, Duration: time.Second}
	os.WriteFile(res.Script, []byte(script), 0o644)
	if c.fail != nil && c.fail(c.calls) {
		res.Stderr = "Traceback: NameError: name 'Boxx' is not defined"
		res.ExitCode = 1
		return res, &cad.RunError{Stage: cad.StageRun, Err: errors.New("exit status 1"), Result: res}
	}
	res.STEP = filepath.Join(dir, part+".step")
	os.WriteFile(res.STEP, []byte("ISO-10303-21;\nEND-ISO-10303-21;\n"), 0o644)
	res.STL = filepath.Join(dir, part+".stl")
	os.WriteFile(res.STL, []byte("solid part\nendsolid part\n"), 0o644)
	res.PNG = filepath.Join(dir, part+".png")
	os.WriteFile(res.PNG, tinyPNG(), 0o644)
	// Extra views, as cad.Runner makes them from the STEP.
	for _, l := range []string{"Front", "Top", "Right", "Iso (opposite corner)"} {
		v := cad.View{Label: l, Path: filepath.Join(dir, strings.ToLower(l[:3])+".svg")}
		os.WriteFile(v.Path, []byte(`<svg xmlns="http://www.w3.org/2000/svg"><line x1="0" y1="0" x2="10" y2="5" stroke="black"/></svg>`), 0o644)
		res.Views = append(res.Views, v)
	}
	return res, nil
}

type rig struct {
	t     *testing.T
	root  string
	be    *backend.Local
	integ *fakes.Integration
	stub  *vision.Stub
	cad   *fakeCAD
	st    *state.File
	f     *Flows
	logs  *bytes.Buffer
	date  time.Time
	now   time.Time // the flows' clock; starts at date
	deps  Deps
}

func newRig(t *testing.T) *rig {
	t.Helper()
	loc, _ := time.LoadLocation("America/Chicago")
	date := time.Date(2026, 11, 23, 6, 0, 0, 0, loc)
	r := &rig{t: t, root: t.TempDir(), integ: fakes.New(), cad: &fakeCAD{}, logs: &bytes.Buffer{}, date: date}
	t.Cleanup(r.integ.Close)
	var err error
	r.be, err = backend.NewLocal(filepath.Join(r.root, "tablet"))
	if err != nil {
		t.Fatal(err)
	}
	r.st, err = state.Open(filepath.Join(r.root, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	r.stub = &vision.Stub{}
	r.now = date
	r.deps = Deps{
		Backend: r.be, Renderer: fakeRenderer{}, Vision: r.stub,
		Integration: sources.NewWebhook(r.integ.URL, ""),
		State:       r.st, CAD: r.cad, WorkDir: filepath.Join(r.root, "work"),
		Clock: func() time.Time { return r.now }, Location: loc,
		Logf:         func(f string, a ...any) { fmt.Fprintf(r.logs, f+"\n", a...) },
		RetryBackoff: -1, PassLock: r.st,
	}
	r.f, err = New(r.deps)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// rebuild recreates the flows with modified deps.
func (r *rig) rebuild(mod func(d *Deps)) {
	r.t.Helper()
	d := r.deps
	mod(&d)
	f, err := New(d)
	if err != nil {
		r.t.Fatal(err)
	}
	r.f = f
}

func (r *rig) folder(name string) string { return filepath.Join(r.be.Root(), name) }

func (r *rig) notebook(folder, name, id string, pages []fakes.NotebookPage, pdfBytes []byte) string {
	r.t.Helper()
	dir, err := fakes.WriteNotebook(r.folder(folder), name, id, pages, pdfBytes)
	if err != nil {
		r.t.Fatal(err)
	}
	return dir
}

// touch bumps every file's mtime so the local backend reports a new version.
func touch(t *testing.T, dir string, d time.Duration) {
	t.Helper()
	ts := time.Now().Add(d)
	filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err == nil {
			os.Chtimes(p, ts, ts)
		}
		return nil
	})
}

func must(t *testing.T) func(Summary, error) Summary {
	t.Helper()
	return func(s Summary, err error) Summary {
		t.Helper()
		return check(t, s, err)
	}
}

func check(t *testing.T, s Summary, err error) Summary {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", s.Flow, err)
	}
	if len(s.Errors) > 0 {
		t.Fatalf("%s: unexpected errors: %v", s.Flow, s.Errors)
	}
	return s
}

func TestNewRequiresDeps(t *testing.T) {
	if _, err := New(Deps{}); err == nil || !strings.Contains(err.Error(), "Backend") {
		t.Fatalf("want missing deps error, got %v", err)
	}
}

func TestTransientFailureAlertsOnceThenGivesUp(t *testing.T) {
	r := newRig(t)
	r.notebook("Sketches", "Notes", "n1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("checkbox")}}, nil)
	r.stub.Err = errors.New("api overloaded")
	for i := 0; i < 3; i++ {
		s, err := r.f.Sketch(context.Background())
		if err != nil || len(s.Errors) != 1 {
			t.Fatalf("pass %d: %v %+v", i, err, s)
		}
	}
	// One "will be retried" alert, then one "given up" alert.
	alerts := r.integ.PostsOfKind("alert")
	if len(alerts) != 2 || !strings.Contains(alerts[0].Body, "retried") || !strings.Contains(alerts[1].Body, "Given up") {
		t.Fatalf("alerts = %+v", alerts)
	}
	s := must(t)(r.f.Sketch(context.Background()))
	if s.Unchanged != 1 || len(r.stub.Calls()) != 3 {
		t.Fatalf("after giving up: %+v, %d calls", s, len(r.stub.Calls()))
	}
	if !strings.Contains(r.logs.String(), "api overloaded") {
		t.Fatalf("failure not logged: %s", r.logs)
	}
}

func TestRefusalIsFinal(t *testing.T) {
	r := newRig(t)
	r.notebook("Sketches", "Notes", "n1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("checkbox")}}, nil)
	r.stub.Err = fmt.Errorf("%w (category cyber)", vision.ErrRefusal)
	r.f.Sketch(context.Background())
	s := must(t)(r.f.Sketch(context.Background()))
	if s.Unchanged != 1 || len(r.integ.PostsOfKind("alert")) != 1 {
		t.Fatalf("refusal should be final: %+v", s)
	}
}

func TestSketchRetryOnceAndRevisions(t *testing.T) {
	r := newRig(t)
	dir := r.notebook("Sketches", "Bracket", "s1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	r.cad.fail = func(call int) bool { return call == 1 }
	s := must(t)(r.f.Sketch(context.Background()))
	if r.cad.calls != 2 {
		t.Fatalf("cad calls = %d, want 2 (one retry)", r.cad.calls)
	}
	var methods []string
	for _, c := range r.stub.Calls() {
		methods = append(methods, c.Method)
	}
	if strings.Join(methods, ",") != "ReadSketch,ReviseSketch" {
		t.Fatalf("vision calls = %v", methods)
	}
	if _, err := os.Stat(filepath.Join(r.folder("Sketches"), "Bracket rev A.pdf")); err != nil {
		t.Fatalf("drawing not uploaded: %v (%+v)", err, s)
	}
	ready := r.integ.PostsOfKind("ready")
	if len(ready) != 1 || ready[0].Title != "Bracket rev A ready" {
		t.Fatalf("ready posts = %+v", r.integ.Posts())
	}
	var exts []string
	for _, f := range ready[0].Files {
		exts = append(exts, filepath.Ext(f.Name))
	}
	if strings.Join(exts, ",") != ".step,.stl,.png,.py" {
		t.Fatalf("attachments = %+v", ready[0].Files)
	}

	// The uploaded drawing is not read back as a sketch; unchanged is skipped.
	s = must(t)(r.f.Sketch(context.Background()))
	if s.Unchanged != 1 || r.cad.calls != 2 {
		t.Fatalf("second pass = %+v", s)
	}

	// Editing the sketch makes rev B.
	fakes.SetPage(dir, "s1", "a", fakes.RM("checkbox"))
	touch(t, dir, time.Minute)
	must(t)(r.f.Sketch(context.Background()))
	if _, err := os.Stat(filepath.Join(r.folder("Sketches"), "Bracket rev B.pdf")); err != nil {
		t.Fatal(err)
	}
}

func TestSketchFailsTwice(t *testing.T) {
	r := newRig(t)
	r.notebook("Sketches", "Bracket", "s1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	r.cad.fail = func(int) bool { return true }
	s, err := r.f.Sketch(context.Background())
	if err != nil || len(s.Errors) != 1 || r.cad.calls != 2 {
		t.Fatalf("got %v %+v calls=%d", err, s, r.cad.calls)
	}
	alerts := r.integ.PostsOfKind("alert")
	if len(alerts) != 1 || !strings.Contains(alerts[0].Body, "NameError") {
		t.Fatalf("alert = %+v", alerts)
	}
	s = must(t)(r.f.Sketch(context.Background()))
	if s.Unchanged != 1 || r.cad.calls != 2 || len(r.integ.PostsOfKind("alert")) != 1 {
		t.Fatalf("a final CAD failure must not be retried: %+v", s)
	}
}

func TestRevLetters(t *testing.T) {
	docs := []core.Doc{{Name: "Bracket rev A"}, {Name: "Bracket rev C"}, {Name: "Other rev Z"}, {Name: "Bracket"}}
	if got := nextRev("Bracket", docs); got != "D" {
		t.Fatalf("nextRev = %s", got)
	}
	if got := nextRev("New", docs); got != "A" {
		t.Fatalf("nextRev = %s", got)
	}
	for in, want := range map[string]string{"Z": "AA", "AZ": "BA", "ZZ": "AAA", "B": "C"} {
		if got := incRev(in); got != want {
			t.Errorf("incRev(%s) = %s, want %s", in, got, want)
		}
	}
	if got := nextRev("X", []core.Doc{{Name: "X rev Z"}, {Name: "X rev AA"}}); got != "AB" {
		t.Fatalf("nextRev after AA = %s", got)
	}
}

func TestSketchMarkupOnNewestRevMakesNextRev(t *testing.T) {
	r := newRig(t)
	r.notebook("Sketches", "Bracket", "s1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	must(t)(r.f.Sketch(context.Background()))
	revA := filepath.Join(r.folder("Sketches"), "Bracket rev A.pdf")
	sheet, err := os.ReadFile(revA)
	if err != nil {
		t.Fatal(err)
	}
	// An untouched rev A is read once (no ink) and never sent to Claude.
	must(t)(r.f.Sketch(context.Background()))
	if n := len(r.stub.Calls()); n != 1 {
		t.Fatalf("vision calls after untouched rev A = %d, want 1", n)
	}

	// The designer writes on rev A: the tablet now has it as an annotated PDF.
	if err := os.Remove(revA); err != nil {
		t.Fatal(err)
	}
	dir := r.notebook("Sketches", "Bracket rev A", "r1", []fakes.NotebookPage{{ID: "p0", RM: fakes.RM("checkbox")}}, sheet)
	touch(t, dir, time.Minute)
	must(t)(r.f.Sketch(context.Background()))
	calls := r.stub.Calls()
	if last := calls[len(calls)-1]; last.Method != "ReviseFromMarkup" {
		t.Fatalf("last vision call = %s, want ReviseFromMarkup", last.Method)
	}
	if _, err := os.Stat(filepath.Join(r.folder("Sketches"), "Bracket rev B.pdf")); err != nil {
		t.Fatalf("rev B not uploaded: %v", err)
	}
	// The markup read got rev A's printed sheet (all its pages) via the record.
	recA, err := loadRevRecord([]string{filepath.Join(r.deps.WorkDir, "sketch", "out")}, "Bracket rev A", "A")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"=== PAGE 1/4 ===", "- Front view\n", "QUESTIONS", "=== PAGE 4/4 ===\nSection title \"Notes & redesign\""} {
		if !strings.Contains(recA.Sheet, want) {
			t.Errorf("rev A record sheet text missing %q:\n%s", want, recA.Sheet)
		}
	}
	ready := r.integ.PostsOfKind("ready")
	if got := ready[len(ready)-1]; got.Title != "Bracket rev B ready" || !strings.Contains(got.Body, "Revised from your markup on Bracket rev A") {
		t.Fatalf("rev B post = %+v", got)
	}

	// Same ink again: nothing new. rev A is no longer the newest, so more
	// ink on it is ignored; ink on rev B would make rev C.
	n := len(r.stub.Calls())
	fakes.SetPage(dir, "r1", "p0", fakes.RM("line"))
	touch(t, dir, 2*time.Minute)
	must(t)(r.f.Sketch(context.Background()))
	if len(r.stub.Calls()) != n {
		t.Fatalf("markup on an old rev reached Claude: %+v", r.stub.Calls()[n:])
	}
	if _, err := os.Stat(filepath.Join(r.folder("Sketches"), "Bracket rev C.pdf")); err == nil {
		t.Fatal("rev C made from markup on an old rev")
	}
}

func TestLoadRevRecordFallsBackToSingleScript(t *testing.T) {
	out := t.TempDir()
	dirs := []string{out}
	if _, err := loadRevRecord(dirs, "Plate rev A", "A"); err == nil {
		t.Fatal("want an error with no record and no script")
	}
	os.WriteFile(filepath.Join(out, "plate_rev_A.py"), []byte("print(1)"), 0o644)
	sr, err := loadRevRecord(dirs, "Plate rev A", "A")
	if err != nil || sr.PartName != "plate" || sr.Build123d != "print(1)" {
		t.Fatalf("fallback = %+v, %v", sr, err)
	}
	// A script named after the drawing beats the old "*_rev_X.py" guess.
	os.WriteFile(filepath.Join(out, "Plate_rev_A.py"), []byte("print(2)"), 0o644)
	if sr, _ := loadRevRecord(dirs, "Plate rev A", "A"); sr.Build123d != "print(2)" {
		t.Fatalf("drawing-named script not preferred: %+v", sr)
	}
	saveRevRecord(out, "Plate rev A", core.SketchResult{PartName: "plate_v2", Build123d: "x"})
	if sr, _ := loadRevRecord(dirs, "Plate rev A", "A"); sr.PartName != "plate_v2" {
		t.Fatalf("record not preferred: %+v", sr)
	}
}

func TestSketchFinalFilesThePart(t *testing.T) {
	r := newRig(t)
	finished := filepath.Join(r.root, "finished")
	r.rebuild(func(d *Deps) { d.FinishedDir = finished })
	r.notebook("Sketches", "Bracket", "s1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	must(t)(r.f.Sketch(context.Background())) // rev A

	// Markup on rev A makes rev B.
	sk := r.folder("Sketches")
	revA := filepath.Join(sk, "Bracket rev A.pdf")
	sheet, _ := os.ReadFile(revA)
	os.Remove(revA)
	dirA := r.notebook("Sketches", "Bracket rev A", "ra", []fakes.NotebookPage{{ID: "p0", RM: fakes.RM("checkbox")}}, sheet)
	touch(t, dirA, time.Minute)
	must(t)(r.f.Sketch(context.Background()))
	if _, err := os.Stat(filepath.Join(sk, "Bracket rev B.pdf")); err != nil {
		t.Fatal(err)
	}

	// FINAL ticked on rev B: no CAD run, no rev C; everything is filed.
	cadCalls := r.cad.calls
	fin := vision.CannedSketch()
	fin.Final = true
	fin.Questions = "Also: print in PETG"
	r.stub.Sketch = &fin
	revB := filepath.Join(sk, "Bracket rev B.pdf")
	sheetB, _ := os.ReadFile(revB)
	os.Remove(revB)
	dirB := r.notebook("Sketches", "Bracket rev B", "rb", []fakes.NotebookPage{{ID: "p0", RM: fakes.RM("checkbox")}}, sheetB)
	touch(t, dirB, 2*time.Minute)
	s := must(t)(r.f.Sketch(context.Background()))
	if r.cad.calls != cadCalls {
		t.Fatalf("CAD ran for a final mark: %+v", s)
	}
	if docs, _ := r.be.List(context.Background(), "/Sketches"); len(docs) != 0 {
		t.Fatalf("/Sketches root not emptied: %+v", docs)
	}
	names := func(folder string) string {
		docs, _ := r.be.List(context.Background(), folder)
		var n []string
		for _, d := range docs {
			n = append(n, d.Name)
		}
		sort.Strings(n)
		return strings.Join(n, ",")
	}
	if got := names("/Sketches/Finished/Bracket"); got != "Bracket rev B" {
		t.Fatalf("Finished/Bracket = %q", got)
	}
	if got := names("/Sketches/Finished/Bracket/Revisions"); got != "Bracket,Bracket rev A" {
		t.Fatalf("Revisions = %q", got)
	}
	for _, p := range []string{
		"Bracket/Bracket rev B.pdf", "Bracket/Bracket rev B.json",
		"Bracket/Revisions/rev A/Bracket rev A.pdf", "Bracket/Revisions/rev A/Bracket rev A.json",
	} {
		if _, err := os.Stat(filepath.Join(finished, p)); err != nil {
			t.Errorf("missing %s: %v", p, err)
		}
	}
	for _, p := range []string{"Bracket/Bracket_rev_B.stl", "Bracket/Revisions/rev A/Bracket_rev_A.stl"} {
		if _, err := os.Stat(filepath.Join(finished, p)); err != nil {
			t.Errorf("missing %s: %v", p, err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(r.root, "work", "sketch", "out", "*")); len(left) != 0 {
		t.Fatalf("work dir not emptied: %v", left)
	}
	ready := r.integ.PostsOfKind("ready")
	last := ready[len(ready)-1]
	if last.Title != "Bracket finished (rev B)" || !strings.Contains(last.Body, "print in PETG") {
		t.Fatalf("finish post = %+v", last)
	}
	var exts []string
	for _, f := range last.Files {
		exts = append(exts, filepath.Ext(f.Name))
	}
	sort.Strings(exts)
	if strings.Join(exts, ",") != ".step,.stl" {
		t.Fatalf("finish attachments = %v", exts)
	}

	// Nothing left to do on the next pass.
	n := len(r.stub.Calls())
	must(t)(r.f.Sketch(context.Background()))
	if len(r.stub.Calls()) != n {
		t.Fatal("finished part reached Claude again")
	}
}

// Two parts whose scripts Claude gives the same part_name keep separate
// files: they are named after the drawing, not the part_name.
func TestSamePartNameDoesNotShareFiles(t *testing.T) {
	r := newRig(t)
	r.notebook("Sketches", "Left bracket", "l1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	r.notebook("Sketches", "Right bracket", "r1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	must(t)(r.f.Sketch(context.Background()))
	out := filepath.Join(r.root, "work", "sketch", "out")
	for _, n := range []string{
		"Left bracket rev A.pdf", "Left bracket rev A.json",
		"Left_bracket_rev_A.step", "Left_bracket_rev_A.stl", "Left_bracket_rev_A.png", "Left_bracket_rev_A.py",
		"Right bracket rev A.pdf", "Right bracket rev A.json",
		"Right_bracket_rev_A.step", "Right_bracket_rev_A.stl", "Right_bracket_rev_A.png", "Right_bracket_rev_A.py",
	} {
		if _, err := os.Stat(filepath.Join(out, n)); err != nil {
			t.Errorf("missing %s: %v", n, err)
		}
	}
	for _, p := range r.integ.PostsOfKind("ready") {
		base := strings.TrimSuffix(p.Title, " ready")
		for _, f := range p.Files {
			if strings.Contains(f.Name, " ") || !strings.HasPrefix(f.Name, fileStem(base)+".") {
				t.Errorf("%q carries %q", p.Title, f.Name)
			}
		}
	}
}

// A dry run writes to its own folder and, on a FINAL tick, files copies
// there: the real revs stay where they are for the real run.
func TestDryRunFinalLeavesRealFilesAlone(t *testing.T) {
	r := newRig(t)
	finished := filepath.Join(r.root, "finished")
	r.rebuild(func(d *Deps) { d.FinishedDir = finished })
	r.notebook("Sketches", "Bracket", "s1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	must(t)(r.f.Sketch(context.Background())) // real rev A
	out := filepath.Join(r.root, "work", "sketch", "out")
	before, _ := filepath.Glob(filepath.Join(out, "*"))

	sk := r.folder("Sketches")
	revA := filepath.Join(sk, "Bracket rev A.pdf")
	sheet, _ := os.ReadFile(revA)
	os.Remove(revA)
	dir := r.notebook("Sketches", "Bracket rev A", "ra", []fakes.NotebookPage{{ID: "p0", RM: fakes.RM("checkbox")}}, sheet)
	touch(t, dir, time.Minute)
	fin := vision.CannedSketch()
	fin.Final = true
	r.stub.Sketch = &fin
	var printed bytes.Buffer
	r.rebuild(func(d *Deps) {
		d.FinishedDir = finished
		d.DryRun = true
		d.Backend = &DryBackend{Real: r.be, Dir: filepath.Join(r.root, "work", "dry-run"), Out: &printed}
		d.State = &OverlayState{Base: r.st}
		d.Integration = &DryIntegration{Out: &printed}
	})
	must(t)(r.f.Sketch(context.Background()))

	after, _ := filepath.Glob(filepath.Join(out, "*"))
	if strings.Join(before, ",") != strings.Join(after, ",") {
		t.Fatalf("dry run changed the real out dir:\nbefore %v\nafter  %v", before, after)
	}
	if _, err := os.Stat(finished); err == nil {
		t.Fatal("dry run wrote to the real finished dir")
	}
	if _, err := os.Stat(filepath.Join(r.root, "work", "dry-run", "finished", "Bracket", "Bracket_rev_A.step")); err != nil {
		t.Fatalf("dry-run copy not filed: %v", err)
	}
	if !strings.Contains(printed.String(), `[dry-run] move "Bracket rev A" to /Sketches/Finished/Bracket`) {
		t.Fatalf("move not printed:\n%s", printed.String())
	}
	if docs, _ := r.be.List(context.Background(), "/Sketches"); len(docs) != 2 {
		t.Fatalf("dry run moved tablet docs: %+v", docs)
	}
}

// Revs made before files were named after the drawing ("<part>_rev_X.*")
// are still filed when the part is finished.
func TestFileRevisionsLegacyNames(t *testing.T) {
	r := newRig(t)
	out, fin := t.TempDir(), t.TempDir()
	saveRevRecord(out, "Plate rev A", core.SketchResult{PartName: "plate"})
	for _, n := range []string{"Plate rev A.pdf", "plate_rev_A.step", "plate_rev_A.stl", "other_rev_A.step"} {
		os.WriteFile(filepath.Join(out, n), []byte("x"), 0o644)
	}
	files, err := r.f.fileRevisions([]string{out}, fin, "Plate", "A", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 {
		t.Fatalf("final files = %v", files)
	}
	if _, err := os.Stat(filepath.Join(out, "other_rev_A.step")); err != nil {
		t.Fatal("another part's file was filed")
	}
}

func TestSketchOnUnrenamedTemplateUsesPartName(t *testing.T) {
	r := newRig(t)
	r.notebook("Sketches", pdf.TemplateName, "t1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	must(t)(r.f.Sketch(context.Background()))
	if _, err := os.Stat(filepath.Join(r.folder("Sketches"), "Dry run block rev A.pdf")); err != nil {
		t.Fatalf("drawing not named from part_name: %v", err)
	}
}

func TestSync(t *testing.T) {
	r := newRig(t)
	r.notebook("Sketches", "Bracket", "s1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	sums, err := r.f.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sums) != 1 || sums[0].Flow != "sketch" || len(sums[0].Docs) != 1 {
		t.Fatalf("sync = %v", sums)
	}
	if !strings.Contains(sums[0].String(), "sketch: 1 doc(s) processed") {
		t.Fatalf("summary string = %s", sums[0])
	}
}

func TestDryRunWrappers(t *testing.T) {
	r := newRig(t)
	var out bytes.Buffer
	base := state.NewMemory()
	base.Mark("old")
	ov := &OverlayState{Base: base}
	f, err := New(Deps{
		Backend:  &DryBackend{Real: r.be, Dir: filepath.Join(r.root, "dry"), Out: &out},
		Renderer: fakeRenderer{}, Vision: vision.NewStub(), Integration: &DryIntegration{Out: &out},
		State: ov, CAD: r.cad, WorkDir: filepath.Join(r.root, "work"), Logf: t.Logf, DryRun: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.notebook("Sketches", "Bracket", "s1", []fakes.NotebookPage{{ID: "a", RM: fakes.RM("line")}}, nil)
	must(t)(f.Sketch(context.Background()))
	o := out.String()
	for _, want := range []string{"[dry-run] event ready", "[dry-run] upload \"Bracket rev A"} {
		if !strings.Contains(o, want) {
			t.Errorf("dry-run output lacks %q:\n%s", want, o)
		}
	}
	if len(r.integ.Posts()) != 0 {
		t.Fatal("dry run sent something")
	}
	if _, err := os.Stat(filepath.Join(r.folder("Sketches"), "Bracket rev A.pdf")); err == nil {
		t.Fatal("dry run uploaded to the backend")
	}
	if !ov.Seen("old") || base.Seen(state.DocKey("sketch", core.Doc{ID: "Sketches/Bracket"})) {
		t.Fatal("overlay state must read base and not write it")
	}
	if entries, _ := os.ReadDir(filepath.Join(r.root, "work", "cache")); len(entries) != 0 {
		t.Fatalf("dry run left cached results: %v", entries)
	}
	// A second dry run reads the sketch again: nothing was recorded.
	out.Reset()
	must(t)(f.Sketch(context.Background()))
	_ = ov
}
