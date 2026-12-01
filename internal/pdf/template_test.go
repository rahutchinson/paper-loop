package pdf

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSketchTemplate(t *testing.T) {
	for _, size := range []PageSize{RM2, PaperPro} {
		d, err := SketchTemplate(Options{Size: size})
		if err != nil {
			t.Fatal(err)
		}
		if n := pageCount(d.PDF); n != 3 {
			t.Fatalf("%s: %d pages, want 3", size.Name, n)
		}
		for _, want := range []string{"Part name", "What it's for / where it goes", "Mates with / fits around (measured sizes)",
			"Material & printer", "Quantity", "Must-haves / constraints", "Main view", "Other views (front / top / side)",
			"Details & sections", "More room", "Notes", "5 mm", "Duplicate this file into /Sketches"} {
			if !strings.Contains(d.Text, want) {
				t.Errorf("%s: Text missing %q:\n%s", size.Name, want, d.Text)
			}
		}
		if _, err := exec.LookPath("pdftoppm"); err != nil {
			continue
		}
		dir := t.TempDir()
		pdfPath := filepath.Join(dir, "t.pdf")
		if err := d.WriteFile(pdfPath); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("pdftoppm", "-r", "40", "-png", pdfPath, filepath.Join(dir, "p")).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm: %v %s", err, out)
		}
		pngs, _ := filepath.Glob(filepath.Join(dir, "p-*.png"))
		if len(pngs) != 3 {
			t.Fatalf("%s: rendered %d pages", size.Name, len(pngs))
		}
		if os.Getenv("PAPERLOOP_KEEP_TEMPLATE") != "" {
			d.WriteFile(os.Getenv("PAPERLOOP_KEEP_TEMPLATE") + "-" + size.Name + ".pdf")
		}
	}
}
