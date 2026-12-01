package pdf

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var chicago = func() *time.Location {
	l, err := time.LoadLocation("America/Chicago")
	if err != nil {
		return time.FixedZone("CST", -6*3600)
	}
	return l
}()

func near(a, b float64) bool { return math.Abs(a-b) < 0.05 }

func TestPresets(t *testing.T) {
	if !near(RM2.WidthMM, 157.80) || !near(RM2.HeightMM, 210.40) {
		t.Errorf("rm2 = %.2f x %.2f", RM2.WidthMM, RM2.HeightMM)
	}
	if !near(PaperPro.WidthMM, 179.69) || !near(PaperPro.HeightMM, 239.58) {
		t.Errorf("paperpro = %.2f x %.2f", PaperPro.WidthMM, PaperPro.HeightMM)
	}
	for in, want := range map[string]string{"": "rm2", "RM2": "rm2", "paperpro": "paperpro", "pro": "paperpro", "157x210": "157x210", "160x200mm": "160x200mm"} {
		got, err := SizeByName(in)
		if err != nil || got.Name != want {
			t.Errorf("SizeByName(%q) = %v, %v; want %s", in, got, err, want)
		}
	}
	for _, bad := range []string{"a4", "10x10", "x", "abcxdef"} {
		if _, err := SizeByName(bad); err == nil {
			t.Errorf("SizeByName(%q) should fail", bad)
		}
	}
}

func pageCount(b []byte) int {
	m := regexp.MustCompile(`/Type /Pages\s*/Kids \[[^\]]*\]\s*/Count (\d+)`).FindSubmatch(b)
	if m == nil {
		m = regexp.MustCompile(`/Count (\d+)`).FindSubmatch(b)
	}
	if m == nil {
		return -1
	}
	var n int
	fmt.Sscan(string(m[1]), &n)
	return n
}

func mediaBox(b []byte) (float64, float64) {
	m := regexp.MustCompile(`/MediaBox \[0 0 ([\d.]+) ([\d.]+)\]`).FindSubmatch(b)
	if m == nil {
		return 0, 0
	}
	var w, h float64
	fmt.Sscan(string(m[1]), &w)
	fmt.Sscan(string(m[2]), &h)
	return w, h
}

func writePNG16(t *testing.T, path string) {
	t.Helper()
	img := image.NewNRGBA64(image.Rect(0, 0, 120, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 120; x++ {
			a := uint16(0xffff)
			if x < 10 {
				a = 0 // transparent strip
			}
			img.Set(x, y, color.NRGBA64{R: uint16(x * 500), G: 0x4000, B: 0x8000, A: a})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

func TestSketchSheet(t *testing.T) {
	dir := t.TempDir()
	pngPath := filepath.Join(dir, "view.png")
	writePNG16(t, pngPath)
	badSVG := filepath.Join(dir, "bad.svg")
	os.WriteFile(badSVG, []byte("<svg><path d='M 0 0 L'/></svg>"), 0o644)

	date := time.Date(2026, 11, 23, 15, 0, 0, 0, chicago)
	cases := []struct {
		name, view, wantView string
		drew                 bool
	}{
		{"svg", "testdata/build123d_plate.svg", "(rendered isometric view of the generated model)", true},
		{"png16", pngPath, "(rendered isometric view of the generated model)", true},
		{"none", "", "(no view was rendered)", false},
		{"missing", filepath.Join(dir, "nope.svg"), "(view could not be read: open ", false},
		{"badsvg", badSVG, "(view could not be read: svg path L", false},
		{"step", filepath.Join(dir, "x.step"), "(view format \".step\" is not supported)", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doc, err := SketchSheet(Options{noCompress: true}, Sketch{
				Name:      "shelf_bracket",
				Rev:       "b",
				Summary:   "L bracket, 40 x 30 mm legs, 4 mm thick, two Ø5 holes 20 mm apart. Assumed 2 mm fillet on the inside corner.",
				ViewPath:  c.view,
				Questions: "- Hole diameter: 5 or 5.5 mm?\n\n* Countersink the holes?",
				Date:      date,
			})
			if err != nil {
				t.Fatal(err)
			}
			if n := pageCount(doc.PDF); n != 3 {
				t.Errorf("pages = %d, want 3 (no extra views)", n)
			}
			for _, want := range []string{
				`Drawing sheet "shelf_bracket rev B" (part shelf_bracket, rev B, 2026-11-23, generated from sketch)`,
				"VIEW\n" + c.wantView,
				"READ FROM YOUR SKETCH\nL bracket, 40 x 30 mm legs, 4 mm thick, two Ø5 holes",
				"Q1. Hole diameter: 5 or 5.5 mm?\n(answer space)\nQ2. Countersink the holes?\n",
				"PART: shelf_bracket\nREV: B\nDATE: 2026-11-23\nSOURCE: generated from sketch\n",
			} {
				if !strings.Contains(doc.Text, want) {
					t.Errorf("text missing %q\n---\n%s", want, doc.Text)
				}
			}
			hasImage := bytes.Contains(doc.PDF, []byte("/Subtype /Image"))
			if c.name == "png16" && !hasImage {
				t.Error("png not embedded")
			}
			// SVG strokes become "l" path operators in the content stream.
			lines := bytes.Count(doc.PDF, []byte(" l\n"))
			if c.name == "svg" && lines < 100 {
				t.Errorf("svg drew only %d segments", lines)
			}
		})
	}
	if SheetName("plate ", "c") != "plate rev C" {
		t.Error(SheetName("plate ", "c"))
	}
}

func TestSketchSheetNoQuestionsManyQuestions(t *testing.T) {
	doc, err := SketchSheet(Options{}, Sketch{Name: "plate", Rev: "A", Date: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(doc.Text, "(None. Mark up anything") {
		t.Errorf("no-questions text missing:\n%s", doc.Text)
	}
	var qs []string
	for i := 0; i < 40; i++ {
		qs = append(qs, fmt.Sprintf("Question %d about a dimension?", i))
	}
	doc, err = SketchSheet(Options{noCompress: true}, Sketch{Name: "plate", Rev: "A", Questions: strings.Join(qs, "\n"), Summary: strings.Repeat("Long summary text. ", 200)})
	if err != nil {
		t.Fatal(err)
	}
	n := pageCount(doc.PDF)
	if n < 5 {
		t.Errorf("pages = %d; 40 questions should flow onto several pages", n)
	}
	for i := range qs {
		if !strings.Contains(doc.Text, fmt.Sprintf("Q%d. Question %d about", i+1, i)) {
			t.Errorf("question %d dropped", i+1)
		}
	}
	if strings.Contains(doc.Text, "more questions") || strings.Contains(doc.Text, "truncated") {
		t.Errorf("sheet still truncates:\n%s", doc.Text)
	}
	if !strings.Contains(doc.Text, fmt.Sprintf("=== PAGE %d/%d ===\nSection title \"Notes & redesign\"", n, n)) {
		t.Errorf("last page is not notes & redesign:\n%s", doc.Text)
	}
}

// A long summary and 8 questions: every question and the whole summary are
// printed (none dropped), page 1 keeps the FINAL box, the views page and the
// notes/redesign page are there, and every page has its footer.
// PAPERLOOP_SHEET_OUT=<file.pdf> keeps the PDF for a look.
func TestSketchSheetMultiPage(t *testing.T) {
	var qs []string
	for i := 1; i <= 8; i++ {
		qs = append(qs, fmt.Sprintf("Question %d: should the hole spacing of feature %d be measured centre to centre or edge to edge, and is 30 mm right?", i, i))
	}
	summary := "Changes: plate thickness 5 -> 6 mm; holes M3 -> M4 (4.5 mm clearance).\n\n" +
		strings.Repeat("A 40 x 22 mm mounting plate with two clearance holes on a 30 mm pitch, modelled flat on the bed. Assumed square corners and through holes. ", 14) +
		"\nLAST-SUMMARY-SENTENCE."
	views := []View{
		{"Front", "testdata/build123d_plate.svg"}, {"Top", "testdata/build123d_plate.svg"},
		{"Right", "testdata/build123d_plate.svg"}, {"Iso (opposite corner)", "testdata/build123d_plate.svg"},
	}
	doc, err := SketchSheet(Options{noCompress: true}, Sketch{Name: "plate", Rev: "B", Summary: summary,
		ViewPath: "testdata/build123d_plate.svg", Views: views, Questions: strings.Join(qs, "\n"),
		Date: time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("PAPERLOOP_SHEET_OUT"); out != "" {
		doc.WriteFile(out)
	}
	n := pageCount(doc.PDF)
	if n < 4 {
		t.Fatalf("pages = %d, want >= 4", n)
	}
	for _, q := range qs {
		if !strings.Contains(doc.Text, q+"\n(answer space)") {
			t.Errorf("question dropped: %q", q)
		}
	}
	for _, want := range []string{
		"=== PAGE 1/", "CHANGES IN THIS REV\nChanges: plate thickness 5 -> 6 mm", "(continued in full on page 3)",
		"FINAL: tick to file this rev as finished",
		"=== PAGE 2/", "Section title \"More views\"", "- Front view\n- Top view\n- Right view\n- Iso (opposite corner) view\n",
		"=== PAGE 3/", "READ FROM YOUR SKETCH\nChanges: plate thickness", "LAST-SUMMARY-SENTENCE.",
		"Design notes: ruled box", "Redesign: large box with a 5 mm grey dot grid",
	} {
		if !strings.Contains(doc.Text, want) {
			t.Errorf("text missing %q", want)
		}
	}
	for i := 1; i <= n; i++ {
		foot := fmt.Sprintf("plate rev B \xb7 page %d/%d", i, n) // cp1252 middle dot in the PDF
		if !bytes.Contains(doc.PDF, []byte(foot)) {
			t.Errorf("footer %q missing", foot)
		}
	}
}

// With poppler installed, check the PDFs really open and the text extracts.
func TestPopplerReadsOutput(t *testing.T) {
	if _, err := exec.LookPath("pdftotext"); err != nil {
		t.Skip("pdftotext not installed")
	}
	dir := t.TempDir()
	date := time.Date(2026, 11, 23, 6, 0, 0, 0, chicago)
	sheet, err := SketchSheet(Options{Size: PaperPro}, Sketch{Name: "plate", Rev: "A", ViewPath: "testdata/build123d_plate.svg", Summary: "A plate.", Date: date})
	if err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]Doc{"sheet.pdf": sheet} {
		path := filepath.Join(dir, name)
		if err := d.WriteFile(path); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("pdftotext", "-layout", path, "-").CombinedOutput()
		if err != nil {
			t.Fatalf("pdftotext %s: %v\n%s", name, err, out)
		}
		want := "generated from sketch"
		if !strings.Contains(string(out), want) {
			t.Errorf("%s text missing %q:\n%s", name, want, out)
		}
	}
}
