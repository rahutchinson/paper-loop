package flows

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/rahutchinson/paper-loop/internal/cad"
	"github.com/rahutchinson/paper-loop/internal/core"
)

// FolderFinished is where finished parts go on the tablet:
// /Sketches/Finished/<model>/ holds the final rev drawing and
// /Sketches/Finished/<model>/Revisions/ the sketch and every earlier rev.
// The sketch flow only lists /Sketches itself, so filed parts drop out of it.
var FolderFinished = path.Join(core.FolderSketches, "Finished")

// Mover is the optional move hook of a Backend (backend.RMAPI and
// backend.Local implement it).
type Mover interface {
	Move(ctx context.Context, doc core.Doc, folder string) error
}

// finishPart files base as finished, with final (a "<base> rev X" doc) as
// the final rev. Server side first (copy and move files, which is safe to
// repeat), then the tablet (earlier revs and the sketch first, the final rev
// last, so a failed pass is retried while the final rev is still in
// /Sketches), then a "ready" event.
func (f *Flows) finishPart(ctx context.Context, base string, finalDoc core.Doc, finalRev string, siblings []core.Doc, sr core.SketchResult, sum *Summary) error {
	mv, ok := f.d.Backend.(Mover)
	if !ok {
		return final(fmt.Errorf("backend %s cannot move documents, so the part cannot be filed", f.d.Backend.Name()))
	}
	model := CleanName(base)
	outDir := filepath.Join(f.d.WorkDir, "sketch", "out")

	// 1. Server files: <FinishedDir>/<model>/ + Revisions/rev X/.
	var finalFiles []string
	if f.d.FinishedDir != "" {
		files, err := f.fileRevisions(outDir, model, finalRev)
		if err != nil {
			return fmt.Errorf("filing CAD files: %w", err)
		}
		finalFiles = files
		sum.act("filed CAD files in %s", filepath.Join(f.d.FinishedDir, model))
	}

	// 2. Tablet.
	dest := path.Join(FolderFinished, model)
	revs := path.Join(dest, "Revisions")
	for _, d := range siblings {
		if d.ID == finalDoc.ID {
			continue
		}
		if d.Name == base || d.Name == model {
			if err := mv.Move(ctx, d, revs); err != nil {
				return fmt.Errorf("move %q: %w", d.Name, err)
			}
			sum.act("moved %s to %s", d.Name, revs)
			continue
		}
		if m := revName.FindStringSubmatch(d.Name); m != nil && (m[1] == base || m[1] == model) {
			if err := mv.Move(ctx, d, revs); err != nil {
				return fmt.Errorf("move %q: %w", d.Name, err)
			}
			sum.act("moved %s to %s", d.Name, revs)
		}
	}
	if err := mv.Move(ctx, finalDoc, dest); err != nil {
		return fmt.Errorf("move %q: %w", finalDoc.Name, err)
	}
	sum.act("moved %s to %s", finalDoc.Name, dest)

	// 3. Tell the integration.
	body := fmt.Sprintf("Marked **final** on the tablet: rev %s.\n\n- Tablet: `%s/` (final drawing), earlier revs and the sketch in `Revisions/`\n", finalRev, dest)
	if f.d.FinishedDir != "" {
		body += fmt.Sprintf("- Files: `%s/` (final STEP, STL, view, script), each earlier rev in `Revisions/rev X/`\n", filepath.Join(f.d.FinishedDir, model))
	}
	if q := strings.TrimSpace(sr.Questions); q != "" {
		body += "\n**Other markup on the final sheet (not applied):**\n" + q + "\n"
	}
	var attach []string
	for _, p := range finalFiles {
		if ext := filepath.Ext(p); ext == ".step" || ext == ".stl" {
			attach = append(attach, p)
		}
	}
	title := fmt.Sprintf("%s finished (rev %s)", model, finalRev)
	link, err := f.d.Integration.Send(ctx, core.Event{Type: core.EventReady, Title: title, Body: body,
		Files: attach, Tags: []string{"paper", "sketch", "cad", "finished"}, Source: &core.EventSource{Flow: "sketch", Doc: finalDoc.Name}})
	if err != nil {
		f.logf("paperloop: finish %q: ready event failed: %v", model, err)
		sum.Errors = append(sum.Errors, fmt.Errorf("finish %q: ready event: %w", model, err))
		return nil
	}
	sum.act("ready: %s %s (%d files)", title, link, len(attach))
	return nil
}

// fileRevisions moves every rev of model out of outDir: the final rev's files
// into <FinishedDir>/<model>/, the others into <FinishedDir>/<model>/Revisions/rev X/.
// A rev's files are "<model> rev X.{pdf,json}" plus "<part>_rev_X.{step,stl,png,py}",
// with <part> from that rev's JSON record. Already-moved files are skipped, so a
// retried pass picks up where it stopped. Returns the final rev's file paths.
func (f *Flows) fileRevisions(outDir, model, finalRev string) ([]string, error) {
	root := filepath.Join(f.d.FinishedDir, model)
	sheets, _ := filepath.Glob(filepath.Join(outDir, globEscape(model)+" rev *.json"))
	sheetPDFs, _ := filepath.Glob(filepath.Join(outDir, globEscape(model)+" rev *.pdf"))
	revSet := map[string]bool{}
	for _, p := range append(sheets, sheetPDFs...) {
		if m := revName.FindStringSubmatch(strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))); m != nil && m[1] == model {
			revSet[m[2]] = true
		}
	}
	revSet[finalRev] = true
	var revList []string
	for r := range revSet {
		revList = append(revList, r)
	}
	sort.Strings(revList)

	var finalFiles []string
	for _, rev := range revList {
		dst := filepath.Join(root, "Revisions", "rev "+rev)
		if rev == finalRev {
			dst = root
		}
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return nil, err
		}
		sheet := fmt.Sprintf("%s rev %s", model, rev)
		names := []string{sheet + ".pdf", sheet + ".json"}
		// The part name comes from the rev's record: still in outDir, or
		// already filed in dst by an earlier, interrupted pass.
		part := ""
		for _, dir := range []string{outDir, dst} {
			if b, err := os.ReadFile(filepath.Join(dir, sheet+".json")); err == nil {
				var sr core.SketchResult
				if json.Unmarshal(b, &sr) == nil && sr.PartName != "" {
					part = sr.PartName
					break
				}
			}
		}
		if part != "" {
			stem := cad.SafeName(part) + "_rev_" + rev
			for _, ext := range []string{".step", ".stl", ".png", ".py"} {
				names = append(names, stem+ext)
			}
		}
		for _, n := range names {
			src, to := filepath.Join(outDir, n), filepath.Join(dst, n)
			if _, err := os.Stat(src); err == nil {
				if err := moveFile(src, to); err != nil {
					return nil, err
				}
			}
			if rev == finalRev {
				if _, err := os.Stat(to); err == nil {
					finalFiles = append(finalFiles, to)
				}
			}
		}
	}
	return finalFiles, nil
}

// moveFile renames, falling back to copy+remove across filesystems.
func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyFile(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}

func globEscape(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)
	return r.Replace(s)
}
