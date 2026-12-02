package render

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	paperloop "github.com/rahutchinson/paper-loop"
	"github.com/rahutchinson/paper-loop/internal/core"
)

func TestParseContentV2SortsByIdxAndDropsDeleted(t *testing.T) {
	js := `{"fileType":"pdf","formatVersion":2,"orientation":"portrait",
	 "cPages":{"pages":[
	  {"id":"c","idx":{"timestamp":"1:2","value":"bc"},"redir":{"timestamp":"1:2","value":2}},
	  {"id":"a","idx":{"timestamp":"1:2","value":"ba"},"redir":{"timestamp":"1:2","value":0}},
	  {"id":"x","idx":{"timestamp":"1:2","value":"bb"},"deleted":{"timestamp":"1:9","value":1}},
	  {"id":"blank","idx":{"timestamp":"1:2","value":"bd"}}
	 ]}}`
	dc, err := parseContent([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	want := []contentPage{{"a", 0}, {"c", 2}, {"blank", -1}}
	if fmt.Sprint(dc.Pages) != fmt.Sprint(want) {
		t.Fatalf("pages = %v, want %v", dc.Pages, want)
	}
	if dc.FileType != "pdf" || dc.Orientation != "portrait" {
		t.Fatalf("got %+v", dc)
	}
}

func TestParseContentV2MissingIdxKeepsListOrder(t *testing.T) {
	js := `{"fileType":"notebook","cPages":{"pages":[{"id":"z"},{"id":"a","idx":{"value":"aa"}}]}}`
	dc, err := parseContent([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	if dc.Pages[0].ID != "z" || dc.Pages[1].ID != "a" {
		t.Fatalf("pages = %v", dc.Pages)
	}
}

func TestParseContentV1(t *testing.T) {
	js := `{"fileType":"pdf","pages":["p1","p2","p3"],"redirectionPageMap":[0,-1,1]}`
	dc, err := parseContent([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	want := []contentPage{{"p1", 0}, {"p2", -1}, {"p3", 1}}
	if fmt.Sprint(dc.Pages) != fmt.Sprint(want) {
		t.Fatalf("pages = %v, want %v", dc.Pages, want)
	}
	nb, err := parseContent([]byte(`{"fileType":"notebook","pages":["n1","n2"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if nb.Pages[0].PDFPage != -1 || len(nb.Pages) != 2 {
		t.Fatalf("notebook pages = %v", nb.Pages)
	}
}

func TestParseContentOddPagesFieldAndGarbage(t *testing.T) {
	if _, err := parseContent([]byte(`{"pages":[{"weird":1}]}`)); err != nil {
		t.Fatalf("odd pages field should be tolerated: %v", err)
	}
	if _, err := parseContent([]byte(`not json`)); err == nil {
		t.Fatal("want error for garbage")
	}
}

func writeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func TestUnzipRejectsTraversalAndBombs(t *testing.T) {
	dir := t.TempDir()
	evil := filepath.Join(dir, "evil.zip")
	writeZip(t, evil, map[string]string{"../escape.txt": "x"})
	if err := unzip(evil, filepath.Join(dir, "out"), 1<<20); err == nil {
		t.Fatal("want error for path traversal")
	}
	if fileExists(filepath.Join(dir, "escape.txt")) {
		t.Fatal("file escaped destination")
	}

	big := filepath.Join(dir, "big.zip")
	writeZip(t, big, map[string]string{"a.rm": strings.Repeat("x", 5000)})
	if err := unzip(big, filepath.Join(dir, "out2"), 1000); err == nil {
		t.Fatal("want error for oversize archive")
	}

	ok := filepath.Join(dir, "ok.zip")
	writeZip(t, ok, map[string]string{"d.content": "{}", "d/p.rm": "rm"})
	if !isZip(ok) || isZip(filepath.Join(dir, "nope")) {
		t.Fatal("isZip wrong")
	}
	if err := unzip(ok, filepath.Join(dir, "out3"), 1<<20); err != nil {
		t.Fatal(err)
	}
	if !fileExists(filepath.Join(dir, "out3", "d", "p.rm")) {
		t.Fatal("missing extracted file")
	}
}

func TestLocatePrefersDocIDAndFindsPDF(t *testing.T) {
	dir := t.TempDir()
	mk := func(rel, body string) {
		p := filepath.Join(dir, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mk("aaa.content", `{"fileType":"notebook","cPages":{"pages":[{"id":"p"}]}}`)
	mk("bbb.content", `{"fileType":"pdf","cPages":{"pages":[{"id":"q","redir":{"value":0}}]}}`)
	mk("bbb.pdf", "%PDF")
	loc, err := locate(dir, "bbb")
	if err != nil {
		t.Fatal(err)
	}
	if loc.ID != "bbb" || loc.PDF != filepath.Join(dir, "bbb.pdf") || loc.Content.Pages[0].ID != "q" {
		t.Fatalf("locate = %+v", loc)
	}
	loc, _ = locate(dir, "")
	if loc.ID != "aaa" || loc.PDF != "" {
		t.Fatalf("default locate = %+v", loc)
	}
	if _, err := locate(t.TempDir(), ""); err == nil {
		t.Fatal("want error for empty dir")
	}
}

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"Daily 2026-11-23": "Daily_2026-11-23",
		"../../etc/passwd": "etc_passwd",
		"":                 "page",
		"...":              "page",
		"bracket/v2 rev A": "bracket_v2_rev_A",
	} {
		if got := slug(in); got != want {
			t.Errorf("slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHashFile(t *testing.T) {
	h, err := HashFile(filepath.Join("testdata", "checkbox.rm"))
	if err != nil || len(h) != 64 || h == EmptyHash {
		t.Fatalf("hash = %q, %v", h, err)
	}
	h2, _ := HashFile(filepath.Join("testdata", "line.rm"))
	if h == h2 {
		t.Fatal("different pages hashed equal")
	}
	if h, _ := HashFile(filepath.Join(t.TempDir(), "missing.rm")); h != EmptyHash {
		t.Fatalf("missing file hash = %q", h)
	}
	if EmptyHash != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("EmptyHash = %s", EmptyHash)
	}
}

// TestHelperProcess stands in for the Python script when
// GO_RENDER_HELPER=1: it reads the job, writes a tiny file per page and
// reports an error for any page whose rm path contains "bad".
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_RENDER_HELPER") != "1" {
		return
	}
	var job struct {
		Pages []scriptPage `json:"pages"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&job); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
	if os.Getenv("GO_RENDER_HELPER_FAIL") == "1" {
		fmt.Fprintln(os.Stderr, "boom from helper")
		os.Exit(1)
	}
	var res struct {
		Pages []scriptResult `json:"pages"`
	}
	for _, p := range job.Pages {
		r := scriptResult{Out: p.Out}
		if p.RM != nil && strings.Contains(*p.RM, "bad") {
			e := "ValueError: bad page"
			r.Error = &e
		} else {
			os.WriteFile(p.Out, []byte(fmt.Sprintf("rm=%v rotate=%d", p.RM != nil, p.Rotate)), 0o644)
		}
		res.Pages = append(res.Pages, r)
	}
	json.NewEncoder(os.Stdout).Encode(res)
	os.Exit(0)
}

func fakeRenderer(t *testing.T) *Renderer {
	t.Helper()
	t.Setenv("GO_RENDER_HELPER", "1")
	script := filepath.Join(t.TempDir(), "render_rm.py")
	os.WriteFile(script, nil, 0o644)
	return &Renderer{Python: []string{os.Args[0], "-test.run=TestHelperProcess", "--"}, Script: script}
}

// notebookDir lays out an unpacked notebook: page order b, a, empty.
func notebookDir(t *testing.T, id string, rms map[string]string, content string) string {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, id), 0o755)
	if err := os.WriteFile(filepath.Join(dir, id+".content"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	for page, src := range rms {
		b, err := os.ReadFile(src)
		if err != nil {
			b = []byte(src) // literal bytes
		}
		os.WriteFile(filepath.Join(dir, id, page+".rm"), b, 0o644)
	}
	return dir
}

const threePageNotebook = `{"fileType":"notebook","cPages":{"pages":[
 {"id":"pb","idx":{"value":"ba"}},{"id":"pa","idx":{"value":"bb"}},{"id":"pempty","idx":{"value":"bc"}}]}}`

func TestRenderPlansPagesHashesAndNames(t *testing.T) {
	r := fakeRenderer(t)
	dir := notebookDir(t, "doc1", map[string]string{
		"pa": filepath.Join("testdata", "checkbox.rm"),
		"pb": filepath.Join("testdata", "line.rm"),
	}, threePageNotebook)
	out := t.TempDir()
	pages, err := r.Render(context.Background(), dir, core.Doc{ID: "doc1", Name: "Inbox 1"}, out)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 3 {
		t.Fatalf("got %d pages", len(pages))
	}
	hb, _ := HashFile(filepath.Join("testdata", "line.rm"))
	ha, _ := HashFile(filepath.Join("testdata", "checkbox.rm"))
	wantHash := []string{hb, ha, EmptyHash}
	for i, p := range pages {
		if p.Index != i || p.DocName != "Inbox 1" || p.Hash != wantHash[i] {
			t.Errorf("page %d = %+v", i, p)
		}
		if want := filepath.Join(out, fmt.Sprintf("Inbox_1-p%03d.png", i+1)); p.PNG != want {
			t.Errorf("PNG = %s, want %s", p.PNG, want)
		}
		if !fileExists(p.PNG) {
			t.Errorf("missing %s", p.PNG)
		}
	}
	// Work dir cleaned up: only the PNGs remain.
	ents, _ := os.ReadDir(out)
	if len(ents) != 3 {
		t.Fatalf("outDir has %d entries", len(ents))
	}
}

func TestRenderFromZipAndLandscape(t *testing.T) {
	r := fakeRenderer(t)
	zp := filepath.Join(t.TempDir(), "doc.rmdoc")
	writeZip(t, zp, map[string]string{
		"d2.content": `{"fileType":"notebook","orientation":"landscape","pages":["p1"]}`,
		"d2/p1.rm":   "fake-rm",
	})
	out := t.TempDir()
	pages, err := r.Render(context.Background(), zp, core.Doc{ID: "d2", Name: "Sketch"}, out)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 1 || pages[0].Hash != hashBytes([]byte("fake-rm")) {
		t.Fatalf("pages = %+v", pages)
	}
	b, _ := os.ReadFile(pages[0].PNG)
	if string(b) != "rm=true rotate=90" {
		t.Fatalf("helper saw %q", b)
	}
}

func TestRenderPartialError(t *testing.T) {
	r := fakeRenderer(t)
	// The helper fails any page whose .rm path contains "bad": only pb has one.
	bad := notebookDir(t, "baddoc", map[string]string{"pb": filepath.Join("testdata", "line.rm")}, threePageNotebook)
	pages, err := r.Render(context.Background(), bad, core.Doc{ID: "baddoc", Name: "x"}, t.TempDir())
	var pe *PartialError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want PartialError", err)
	}
	if len(pe.Failed) != 1 || pe.Failed[0].Index != 0 || !strings.Contains(pe.Error(), "bad page") {
		t.Fatalf("partial = %+v", pe)
	}
	if len(pages) != 2 || pages[0].Index != 1 {
		t.Fatalf("pages = %+v", pages)
	}
}

func TestRenderScriptFailureAndMissingInputs(t *testing.T) {
	r := fakeRenderer(t)
	t.Setenv("GO_RENDER_HELPER_FAIL", "1")
	dir := notebookDir(t, "doc1", nil, threePageNotebook)
	_, err := r.Render(context.Background(), dir, core.Doc{ID: "doc1", Name: "x"}, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "boom from helper") {
		t.Fatalf("err = %v", err)
	}
	if _, err := r.Render(context.Background(), filepath.Join(t.TempDir(), "nope"), core.Doc{}, t.TempDir()); err == nil {
		t.Fatal("want error for missing download")
	}
	txt := filepath.Join(t.TempDir(), "a.txt")
	os.WriteFile(txt, []byte("hi"), 0o644)
	if _, err := r.Render(context.Background(), txt, core.Doc{}, t.TempDir()); err == nil {
		t.Fatal("want error for unsupported file")
	}
}

func TestScriptPathFallsBackToEmbedded(t *testing.T) {
	t.Setenv("PAPERLOOP_SCRIPTS", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	if _, err := FindScript(ScriptName); err == nil {
		t.Skip("a scripts/ folder is beside the test binary")
	}
	p, err := ScriptPath()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil || !bytes.Equal(b, paperloop.RenderScript) || len(b) == 0 {
		t.Fatalf("embedded copy at %s: %d bytes, %v", p, len(b), err)
	}
	if p2, _ := ScriptPath(); p2 != p {
		t.Fatalf("second call = %s, want %s", p2, p)
	}
}

func TestFindScriptFromRepo(t *testing.T) {
	p, err := FindScript(ScriptName)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(filepath.Dir(p)) != "scripts" {
		t.Fatalf("found %s", p)
	}
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, ScriptName), nil, 0o644)
	t.Setenv("PAPERLOOP_SCRIPTS", d)
	if p, _ := FindScript(ScriptName); p != filepath.Join(d, ScriptName) {
		t.Fatalf("env override ignored: %s", p)
	}
}

func TestRenderImageIsOnePage(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "Photo of note.jpg")
	if err := os.WriteFile(src, []byte("jpeg bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	// Zero Renderer with no script: images need no Python.
	r := &Renderer{Script: "/nonexistent/render_rm.py"}
	doc := core.Doc{ID: "Inbox/Photo of note.jpg", Name: "Photo of note"}
	pages, err := r.Render(context.Background(), src, doc, out)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 1 || pages[0].Index != 0 || pages[0].DocName != "Photo of note" ||
		pages[0].Hash != hashBytes([]byte("jpeg bytes")) || pages[0].Hash == EmptyHash ||
		filepath.Ext(pages[0].PNG) != ".jpg" {
		t.Fatalf("pages = %+v", pages)
	}
	if b, err := os.ReadFile(pages[0].PNG); err != nil || string(b) != "jpeg bytes" {
		t.Errorf("copy = %q %v", b, err)
	}
	empty := filepath.Join(dir, "empty.png")
	os.WriteFile(empty, nil, 0o644)
	if _, err := r.Render(context.Background(), empty, doc, out); err == nil {
		t.Error("empty image should error")
	}
}
