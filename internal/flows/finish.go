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
	finishedDir := f.finishedDir()

	// 1. Server files: <FinishedDir>/<model>/ + Revisions/rev X/.
	var finalFiles []string
	if finishedDir != "" {
		files, err := f.fileRevisions(f.readDirs(), finishedDir, model, finalRev, !f.d.DryRun)
		if err != nil {
			return fmt.Errorf("filing CAD files: %w", err)
		}
		finalFiles = files
		sum.act("filed CAD files in %s", filepath.Join(finishedDir, model))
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
	if finishedDir != "" {
		body += fmt.Sprintf("- Files: `%s/` (final STEP, STL, view, script), each earlier rev in `Revisions/rev X/`\n", filepath.Join(finishedDir, model))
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

// fileRevisions files every rev of model found in srcDirs: the final rev's
// files into <finishedDir>/<model>/, the others into
// <finishedDir>/<model>/Revisions/rev X/. A rev's files are
// "<model> rev X.{pdf,json}" plus "<model>_rev_X.{step,stl,png,py}" (spaces
// as underscores); revs made before files were named after the drawing
// have "<part>_rev_X.*" instead, with <part> from
// that rev's JSON record. With move the files are moved (a real finish);
// without it they are copied (a dry run). Already-filed files are skipped,
// so a retried pass picks up where it stopped. Returns the final rev's file
// paths.
func (f *Flows) fileRevisions(srcDirs []string, finishedDir, model, finalRev string, move bool) ([]string, error) {
	root := filepath.Join(finishedDir, model)
	revSet := map[string]bool{finalRev: true}
	for _, dir := range srcDirs {
		sheets, _ := filepath.Glob(filepath.Join(dir, globEscape(model)+" rev *.json"))
		sheetPDFs, _ := filepath.Glob(filepath.Join(dir, globEscape(model)+" rev *.pdf"))
		for _, p := range append(sheets, sheetPDFs...) {
			if m := revName.FindStringSubmatch(strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))); m != nil && m[1] == model {
				revSet[m[2]] = true
			}
		}
	}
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
		for _, ext := range []string{".step", ".stl", ".png", ".py"} {
			names = append(names, fileStem(sheet)+ext)
		}
		// Older revs: the part name comes from the rev's record, still in
		// a source dir or already filed in dst by an earlier, interrupted pass.
		for _, dir := range append(append([]string{}, srcDirs...), dst) {
			if b, err := os.ReadFile(filepath.Join(dir, sheet+".json")); err == nil {
				var sr core.SketchResult
				if json.Unmarshal(b, &sr) == nil && sr.PartName != "" {
					stem := cad.SafeName(sr.PartName) + "_rev_" + rev
					for _, ext := range []string{".step", ".stl", ".png", ".py"} {
						names = append(names, stem+ext)
					}
					break
				}
			}
		}
		seen := map[string]bool{}
		for _, n := range names {
			if seen[n] {
				continue // a legacy part name can give the same stem
			}
			seen[n] = true
			to := filepath.Join(dst, n)
			for _, dir := range srcDirs {
				src := filepath.Join(dir, n)
				if _, err := os.Stat(src); err != nil {
					continue
				}
				var err error
				if move {
					err = moveFile(src, to)
				} else {
					err = copyFile(src, to)
				}
				if err != nil {
					return nil, err
				}
				break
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
