package flows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/rahutchinson/paper-loop/internal/cad"
	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/pdf"
	"github.com/rahutchinson/paper-loop/internal/render"
	"github.com/rahutchinson/paper-loop/internal/state"
)

// revName matches the drawings this flow uploads ("<name> rev <letters>"),
// which must not be read back as new sketches.
var revName = regexp.MustCompile(`^(.*) rev ([A-Z]+)$`)

// Sketch processes every changed notebook in /Sketches: Claude reads the
// dimensioned sketch and writes build123d code, the code runs in a
// sandboxed-ish subprocess (internal/cad: temp dir, timeout, stripped env);
// on a retryable failure Claude gets the stderr and one more try. The result
// goes back as a drawing "<name> rev <letter>" in /Sketches plus a "ready" event
// "ready" post with the STEP attached.
func (f *Flows) Sketch(ctx context.Context) (Summary, error) {
	sum := Summary{Flow: "sketch"}
	if f.d.CAD == nil {
		return sum, errors.New("sketch: no CAD runner configured")
	}
	done, err := f.begin(ctx)
	if err != nil {
		return sum, err
	}
	defer done()
	docs, err := f.d.Backend.List(ctx, core.FolderSketches)
	if err != nil {
		return sum, fmt.Errorf("sketch: list %s: %w", core.FolderSketches, err)
	}
	f.present(ctx, core.FolderSketches, docs)
	for _, doc := range docs {
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		if doc.Kind == "epub" {
			continue
		}
		scope, base := "sketch", doc.Name
		if m := revName.FindStringSubmatch(doc.Name); m != nil {
			// A drawing this flow uploaded. Ink on the newest rev is markup
			// for the next one; older revs are history and are left alone.
			if nextRev(m[1], docs) != incRev(m[2]) {
				continue
			}
			scope, base = "sketch-markup", m[1]
		}
		bk := state.DocKey(scope, doc)
		coarse := coarseTime(doc)
		if !f.admit(ctx, scope, doc, bk, coarse, &sum) {
			continue
		}
		dk := bk
		err := f.sketchDoc(ctx, scope, base, doc, docs, &sum, coarse, &dk)
		f.settle(ctx, scope, doc, dk, bk, err, &sum)
	}
	return sum, ctx.Err()
}

// sketchDoc handles one doc. scope is "sketch" for a sketch notebook (Claude
// reads it from scratch) or "sketch-markup" for ink on the newest
// "<base> rev X" drawing (Claude revises rev X's script from the markup).
// Either way the result is uploaded as the next rev of base.
func (f *Flows) sketchDoc(ctx context.Context, scope, base string, doc core.Doc, siblings []core.Doc, sum *Summary, coarse bool, dk *string) error {
	work, err := f.scratch("sketch")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	pages, partial, err := f.fetchPages(ctx, doc, work)
	if err != nil {
		return err
	}
	if coarse {
		*dk = contentKey(scope, doc, pages)
		if f.d.State.Seen(*dk) {
			return errUnchanged
		}
	}
	var inked []core.Page
	anyNew := false
	for _, p := range pages {
		if p.Hash == render.EmptyHash {
			continue
		}
		inked = append(inked, p)
		if !f.d.State.Seen(state.PageKey(scope, doc.ID, p.Hash)) {
			anyNew = true
		}
	}
	if len(inked) == 0 || !anyNew {
		if partial != nil {
			return final(partial)
		}
		return nil
	}
	sum.Docs = append(sum.Docs, doc.Name)
	sum.Pages += len(inked)

	// Claude's reading is cached per page set, so a CAD failure on our side
	// (uv missing, warm-up, restart) is retried without paying Claude again.
	cache := f.cachePath(scope, doc.ID, inked)
	outDir := f.outDir()
	var sr core.SketchResult
	if f.cacheGet(cache, &sr) && sr.Build123d != "" {
		f.logf("paperloop: sketch %q: reusing Claude's reading from the failed attempt", doc.Name)
	} else if scope == "sketch-markup" {
		mr, ok := f.d.Vision.(MarkupReviser)
		if !ok {
			return final(errors.New("this Claude client cannot revise from markup"))
		}
		m := revName.FindStringSubmatch(doc.Name)
		prev, err := loadRevRecord(f.readDirs(), doc.Name, m[2])
		if err != nil {
			return final(err)
		}
		sr, err = mr.ReviseFromMarkup(ctx, inked, prev, m[2])
		if err != nil {
			return fmt.Errorf("claude: %w", err)
		}
		f.cachePut(cache, sr)
	} else {
		sr, err = f.d.Vision.ReadSketch(ctx, inked)
		if err != nil {
			return fmt.Errorf("claude: %w", err)
		}
		f.cachePut(cache, sr)
	}
	markPages := func() {
		for _, p := range inked {
			f.mark(state.PageKey(scope, doc.ID, p.Hash))
		}
	}
	if scope == "sketch-markup" && sr.Final {
		// FINAL ticked on the newest rev: file the part instead of revising it.
		m := revName.FindStringSubmatch(doc.Name)
		if err := f.finishPart(ctx, base, doc, m[2], siblings, sr, sum); err != nil {
			return err
		}
		markPages()
		os.Remove(cache)
		return nil
	}
	res, err := f.d.CAD.Run(ctx, sr.Build123d, sr.PartName)
	if err != nil && cad.IsRetryable(err) {
		rev, ok := f.d.Vision.(SketchReviser)
		if ok {
			f.logf("paperloop: sketch %q: CAD run failed (%v); asking Claude for one fix", doc.Name, err)
			res.Cleanup()
			sr2, rerr := rev.ReviseSketch(ctx, inked, sr, cad.Feedback(err))
			if rerr != nil {
				return fmt.Errorf("claude revise: %w (first run: %v)", rerr, err)
			}
			sr = sr2
			f.cachePut(cache, sr)
			res, err = f.d.CAD.Run(ctx, sr.Build123d, sr.PartName)
			sum.act("cad retry with stderr fed back to Claude")
		}
	}
	defer res.Cleanup()
	if err != nil {
		if ctx.Err() != nil || !cad.IsRetryable(err) {
			// Our side (uv missing, warm-up, temp dir, SVG conversion,
			// shutdown): not the script's fault, so keep the pages and
			// Claude's reading for the next pass.
			return fmt.Errorf("%w\n\n%s", err, oneLine(cad.Feedback(err), 2000))
		}
		markPages()
		os.Remove(cache)
		return final(fmt.Errorf("%w\n\n%s", err, oneLine(cad.Feedback(err), 2000)))
	}

	if scope == "sketch" && strings.HasPrefix(base, pdf.TemplateName) && sr.PartName != "" {
		// An unrenamed copy of the new-sketch template: name the part from
		// the drawing, so two such copies do not become revs of one part.
		base = templatePartName(sr.PartName)
	}
	rev := nextRev(base, siblings)
	// The tablet name may hold "/" (or "..", control chars): never use it
	// raw as a file name. The drawing's visible name is the cleaned one.
	sheetName := pdf.SheetName(CleanName(base), rev)
	view := res.SVG
	if view == "" {
		view = res.PNG
	}
	if res.ViewsErr != nil {
		// The sheet still works with whatever views exist (or none).
		f.logf("paperloop: sketch %q: extra views: %v", doc.Name, res.ViewsErr)
	}
	var views []pdf.View
	for _, v := range res.Views {
		views = append(views, pdf.View{Label: v.Label, Path: v.Path})
	}
	sheet, err := pdf.SketchSheet(f.d.PDF, pdf.Sketch{Name: base, Rev: rev, Summary: sr.Summary,
		ViewPath: view, Views: views, Questions: sr.Questions, Date: f.now()})
	if err != nil {
		return fmt.Errorf("drawing: %w", err)
	}
	sr.Sheet = sheet.Text
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	sheetPath := filepath.Join(outDir, sheetName+".pdf")
	if err := sheet.WriteFile(sheetPath); err != nil {
		return err
	}
	if err := f.d.Backend.Upload(ctx, sheetPath, core.FolderSketches); err != nil {
		return fmt.Errorf("upload %s: %w", sheetName, err)
	}
	sum.act("uploaded %s/%s", core.FolderSketches, sheetName)
	// What the next markup pass needs to revise this rev.
	if err := saveRevRecord(outDir, sheetName, sr); err != nil {
		f.logf("paperloop: sketch %q: saving rev record: %v", sheetName, err)
	}
	markPages()
	os.Remove(cache)

	// Attachments are named after the drawing, spaces as underscores
	// ("<name>_rev_X.step", ...): the notebook name is unique on the
	// tablet, so two parts never overwrite each other's files, and the
	// files are found under the name the designer gave the part.
	stem := fileStem(sheetName)
	var files []string
	for _, a := range [][2]string{{res.STEP, ".step"}, {res.STL, ".stl"}, {res.PNG, ".png"}, {res.Script, ".py"}} {
		if a[0] == "" {
			continue
		}
		dst := filepath.Join(outDir, stem+a[1])
		if err := copyFile(a[0], dst); err != nil {
			f.logf("paperloop: sketch: copying %s: %v", a[0], err)
			continue
		}
		files = append(files, dst)
	}
	body := strings.TrimSpace(sr.Summary)
	if scope == "sketch-markup" {
		body = "Revised from your markup on " + doc.Name + ".\n\n" + body
	}
	if q := strings.TrimSpace(sr.Questions); q != "" {
		body += "\n\n**Questions:**\n" + q
	}
	body += fmt.Sprintf("\n\nDrawing uploaded to %s/%s. CAD run took %s.", core.FolderSketches, sheetName, res.Duration.Round(100_000_000))
	link, err := f.d.Integration.Send(ctx, core.Event{Type: core.EventReady, Title: sheetName + " ready", Body: body,
		Files: files, Tags: []string{"paper", "sketch", "cad"}, Source: &core.EventSource{Flow: scope, Doc: doc.Name}})
	if err != nil {
		// The drawing is on the tablet already; do not redo Claude + CAD.
		f.logf("paperloop: sketch %q: ready event failed: %v", doc.Name, err)
		sum.Errors = append(sum.Errors, fmt.Errorf("sketch %q: ready event: %w", doc.Name, err))
		return nil
	}
	sum.act("ready: %s %s (%d files)", sheetName+" ready", link, len(files))
	return nil
}

// nextRev returns the next revision letter for name among the folder's docs:
// "A" when none exist, then "B", ... "Z", "AA", ...
func nextRev(name string, docs []core.Doc) string {
	best := ""
	for _, d := range docs {
		m := revName.FindStringSubmatch(d.Name)
		if m == nil || (m[1] != name && m[1] != CleanName(name)) {
			continue
		}
		if len(m[2]) > len(best) || (len(m[2]) == len(best) && m[2] > best) {
			best = m[2]
		}
	}
	return incRev(best)
}

func incRev(s string) string {
	if s == "" {
		return "A"
	}
	b := []byte(s)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 'Z' {
			b[i]++
			return string(b)
		}
		b[i] = 'A'
	}
	return "A" + string(b)
}

// MarkupReviser is the optional markup hook of a Vision (vision.Claude and
// vision.Stub implement it): pages are the rev drawing with the designer's ink on
// it, prev is what produced that rev.
type MarkupReviser interface {
	ReviseFromMarkup(ctx context.Context, pages []core.Page, prev core.SketchResult, rev string) (core.SketchResult, error)
}

// saveRevRecord writes <outDir>/<sheetName>.json: the SketchResult (script,
// part name, summary, and the sheet's printed text in Sheet) behind an
// uploaded rev, for the next markup pass.
func saveRevRecord(outDir, sheetName string, sr core.SketchResult) error {
	b, err := json.MarshalIndent(sr, "", "  ")
	if err != nil {
		return err
	}
	return state.WriteFileAtomic(filepath.Join(outDir, sheetName+".json"), b, 0o644)
}

// loadRevRecord finds what produced the drawing docName ("<base> rev X"),
// looking in each of dirs in turn: the JSON record, or for revs made before
// records existed, the rev's script ("<base> rev X.py", or the single
// "*_rev_X.py" from before files were named after the drawing).
func loadRevRecord(dirs []string, docName, rev string) (core.SketchResult, error) {
	var sr core.SketchResult
	sheet := CleanName(docName)
	for _, dir := range dirs {
		if b, err := os.ReadFile(filepath.Join(dir, sheet+".json")); err == nil {
			if err := json.Unmarshal(b, &sr); err != nil {
				return sr, fmt.Errorf("rev record for %q: %w", docName, err)
			}
			return sr, nil
		}
	}
	for _, dir := range dirs {
		if b, err := os.ReadFile(filepath.Join(dir, fileStem(sheet)+".py")); err == nil {
			sr.Build123d = string(b)
			return sr, nil
		}
	}
	var matches []string
	for _, dir := range dirs {
		m, _ := filepath.Glob(filepath.Join(dir, "*_rev_"+rev+".py"))
		matches = append(matches, m...)
	}
	if len(matches) != 1 {
		return sr, fmt.Errorf("no saved script for %q, so its markup can't be applied (found %d candidate scripts); "+
			"edit the original sketch notebook instead", docName, len(matches))
	}
	b, err := os.ReadFile(matches[0])
	if err != nil {
		return sr, err
	}
	sr.Build123d = string(b)
	sr.PartName = strings.TrimSuffix(filepath.Base(matches[0]), "_rev_"+rev+".py")
	return sr, nil
}

// fileStem is the file name stem of a rev's CAD files: the drawing's name
// with spaces as underscores ("Shelf bracket rev B" -> "Shelf_bracket_rev_B").
// The drawing PDF keeps the spaces, since its name is the tablet's.
func fileStem(sheet string) string { return strings.ReplaceAll(sheet, " ", "_") }

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}

// templatePartName turns Claude's snake_case part_name into a sheet name:
// "shelf_bracket" -> "Shelf bracket".
func templatePartName(part string) string {
	s := strings.TrimSpace(strings.ReplaceAll(part, "_", " "))
	if s == "" {
		return part
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
