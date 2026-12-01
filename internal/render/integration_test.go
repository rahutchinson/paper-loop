package render

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/rahutchinson/paper-loop/internal/core"
)

// These tests run the real scripts/render_rm.py through uv. They need uv and
// either network or a warm uv cache for rmscene/Pillow; they skip only when
// uv itself is missing.

func needUV(t *testing.T) *Renderer {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode: skipping uv-backed render")
	}
	uv := UVPath()
	if _, err := exec.LookPath(uv); err != nil {
		t.Skipf("uv not available: %v", err)
	}
	return New()
}

// minimalPDF builds a one-or-more page US-letter PDF whose pages are filled
// light grey, enough for pdftoppm.
func minimalPDF(t *testing.T, path string, pages int) {
	t.Helper()
	var buf bytes.Buffer
	var offsets []int
	obj := func(body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", len(offsets), body)
	}
	buf.WriteString("%PDF-1.4\n")
	obj("<< /Type /Catalog /Pages 2 0 R >>")
	kids := ""
	for i := 0; i < pages; i++ {
		kids += fmt.Sprintf("%d 0 R ", 4+2*i)
	}
	obj(fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", kids, pages))
	stream := "0.8 g 0 0 612 792 re f"
	obj(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	for i := 0; i < pages; i++ {
		obj("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 3 0 R >>")
		obj("<< >>") // filler so page objects stay at 4+2i
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, o := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xref)
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func loadPNG(t *testing.T, path string) image.Image {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// countDark counts pixels darker than thr (0-255 luma) inside r.
func countDark(img image.Image, r image.Rectangle, thr uint32) int {
	n := 0
	r = r.Intersect(img.Bounds())
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			cr, cg, cb, _ := img.At(x, y).RGBA()
			if (cr>>8+cg>>8+cb>>8)/3 < thr {
				n++
			}
		}
	}
	return n
}

func screen(x, y int) image.Point { return image.Pt(x+702, y) }

func around(p image.Point, d int) image.Rectangle {
	return image.Rect(p.X-d, p.Y-d, p.X+d+1, p.Y+d+1)
}

func TestIntegrationNotebookStrokes(t *testing.T) {
	r := needUV(t)
	dir := notebookDir(t, "nb", map[string]string{
		"pa": filepath.Join("testdata", "checkbox.rm"),
		"pb": filepath.Join("testdata", "line.rm"),
	}, threePageNotebook)
	pages, err := r.Render(context.Background(), dir, core.Doc{ID: "nb", Name: "Inbox"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 3 {
		t.Fatalf("got %d pages", len(pages))
	}
	full := image.Rect(0, 0, 1404, 1872)

	line := loadPNG(t, pages[0].PNG) // pb: diagonal (-400,600)->(400,1200)
	if line.Bounds() != full {
		t.Fatalf("bounds %v", line.Bounds())
	}
	if countDark(line, around(screen(0, 900), 4), 100) == 0 {
		t.Error("diagonal line missing at its midpoint")
	}

	box := loadPNG(t, pages[1].PNG) // pa: checkbox + rule at y=260
	if countDark(box, around(screen(-600, 240), 4), 100) == 0 {
		t.Error("checkbox edge missing")
	}
	if countDark(box, around(screen(0, 260), 4), 100) == 0 {
		t.Error("rule missing")
	}
	if n := countDark(box, image.Rect(0, 1000, 1404, 1872), 250); n != 0 {
		t.Errorf("%d stray dark pixels in lower half", n)
	}
	if total := countDark(box, full, 128); total < 1000 {
		t.Errorf("only %d ink pixels on checkbox page", total)
	}

	blank := loadPNG(t, pages[2].PNG)
	if n := countDark(blank, full, 250); n != 0 || pages[2].Hash != EmptyHash {
		t.Errorf("blank page has %d dark pixels, hash %s", n, pages[2].Hash)
	}
}

func TestIntegrationPDFBackgroundFromRmdoc(t *testing.T) {
	r := needUV(t)
	if _, err := exec.LookPath(r.Pdftoppm); err != nil {
		t.Skipf("pdftoppm missing: %v", err)
	}
	src := t.TempDir()
	minimalPDF(t, filepath.Join(src, "pdf.pdf"), 2)
	pdfBytes, _ := os.ReadFile(filepath.Join(src, "pdf.pdf"))
	rm, _ := os.ReadFile(filepath.Join("testdata", "checkbox.rm"))
	zp := filepath.Join(t.TempDir(), "Daily.rmdoc")
	writeZip(t, zp, map[string]string{
		"dd.content": `{"fileType":"pdf","cPages":{"pages":[
		   {"id":"p0","idx":{"value":"ba"},"redir":{"value":0}},
		   {"id":"p1","idx":{"value":"bb"},"redir":{"value":1}}]}}`,
		"dd.pdf":   string(pdfBytes),
		"dd/p1.rm": string(rm),
	})
	pages, err := r.Render(context.Background(), zp, core.Doc{ID: "dd", Name: "Daily 2026-11-23"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 2 || pages[0].Hash != EmptyHash || pages[1].Hash == EmptyHash {
		t.Fatalf("pages = %+v", pages)
	}
	p0 := loadPNG(t, pages[0].PNG)
	// Background only: light grey (0.8 g ~ 204) in the middle, no ink.
	if countDark(p0, around(image.Pt(700, 1000), 2), 220) == 0 {
		t.Error("page 1 background not grey")
	}
	if countDark(p0, image.Rect(0, 0, 1404, 1800), 150) != 0 {
		t.Error("page 1 should have no ink")
	}
	p1 := loadPNG(t, pages[1].PNG)
	if countDark(p1, around(screen(0, 260), 4), 100) == 0 {
		t.Error("strokes not composited over PDF page 2")
	}
	if countDark(p1, around(image.Pt(700, 1000), 2), 220) == 0 {
		t.Error("page 2 background not grey")
	}
}

func TestIntegrationBarePDF(t *testing.T) {
	r := needUV(t)
	if _, err := exec.LookPath(r.Pdftoppm); err != nil {
		t.Skipf("pdftoppm missing: %v", err)
	}
	p := filepath.Join(t.TempDir(), "book.pdf")
	minimalPDF(t, p, 3)
	pages, err := r.Render(context.Background(), p, core.Doc{Name: "book"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 3 {
		t.Fatalf("got %d pages", len(pages))
	}
}

func TestIntegrationCorruptPageIsPartial(t *testing.T) {
	r := needUV(t)
	dir := notebookDir(t, "nb", map[string]string{
		"pa": filepath.Join("testdata", "checkbox.rm"),
		"pb": "this is not a v6 file",
	}, threePageNotebook)
	pages, err := r.Render(context.Background(), dir, core.Doc{ID: "nb", Name: "x"}, t.TempDir())
	pe, ok := err.(*PartialError)
	if !ok || len(pe.Failed) != 1 || pe.Failed[0].Index != 0 {
		t.Fatalf("err = %v", err)
	}
	if len(pages) != 2 {
		t.Fatalf("pages = %+v", pages)
	}
}

// TestFixturesReproducible regenerates the committed .rm fixtures with
// scripts/make_rm_fixture.py and checks they are byte-identical, so the
// testdata is known to come from rmscene's writer.
func TestFixturesReproducible(t *testing.T) {
	needUV(t)
	gen, err := FindScript("make_rm_fixture.py")
	if err != nil {
		t.Fatal(err)
	}
	for _, shape := range []string{"checkbox", "line", "highlight", "empty"} {
		out := filepath.Join(t.TempDir(), shape+".rm")
		cmd := exec.Command(UVPath(), "run", "--no-project", "--quiet", "--with", "rmscene=="+RmsceneVersion,
			"python", "-I", gen, out, shape)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", shape, err, b)
		}
		got, _ := os.ReadFile(out)
		want, _ := os.ReadFile(filepath.Join("testdata", shape+".rm"))
		if !bytes.Equal(got, want) {
			t.Errorf("%s.rm differs from regenerated fixture", shape)
		}
	}
}

// TestPythonUnitTests runs scripts/test_render_rm.py so `go test` covers the
// helper too.
func TestPythonUnitTests(t *testing.T) {
	needUV(t)
	script, err := FindScript("test_render_rm.py")
	if err != nil {
		t.Fatal(err)
	}
	args := append(DefaultPython()[1:], "-m", "unittest", "discover", "-s", filepath.Dir(script), "-p", "test_render_rm.py")
	cmd := exec.Command(UVPath(), args...)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("python tests: %v\n%s", err, b)
	}
}
