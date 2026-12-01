package vision

import (
	"strings"
	"testing"

	"github.com/rahutchinson/paper-loop/internal/core"
)

// The markup read gets the rev sheet's printed text (saved in the rev
// record) and is told what each page of the multi-page sheet is for.
func TestMarkupInstructionPrintedSheet(t *testing.T) {
	pages := []core.Page{{Index: 0, DocName: "plate rev B"}, {Index: 3, DocName: "plate rev B"}}
	prev := core.SketchResult{PartName: "plate", Summary: "A plate.", Build123d: "print(1)",
		Sheet: "Drawing sheet \"plate rev B\"\n=== PAGE 1/4 ===\nQ1. Hole size?\n(answer space)\n"}
	got := markupInstruction(pages, prev, "B")
	for _, want := range []string{
		"page indexes 0, 3", "<printed_sheet>\nDrawing sheet \"plate rev B\"", "Q1. Hole size?\n(answer space)\n</printed_sheet>",
		"on ANY page", `"Design notes"`, `"Redesign" box is new or changed geometry`, "FINAL box in the page-1 title block",
		"<previous_script>\nprint(1)\n</previous_script>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("instruction missing %q:\n%s", want, got)
		}
	}
	prev.Sheet = ""
	if got := markupInstruction(pages, prev, "B"); strings.Contains(got, "</printed_sheet>") || !strings.Contains(got, "printed text of this sheet is not available") {
		t.Errorf("no-sheet fallback wrong:\n%s", got)
	}
}
