// Package render turns a downloaded reMarkable document (Backend.Download
// output) into one PNG per page, implementing core.Renderer.
//
// Go does the bookkeeping: unpacking the .rmdoc/.zip, reading page order from
// the .content file, hashing each page's .rm bytes and rasterising PDF
// backgrounds with pdftoppm. The strokes themselves are drawn by
// scripts/render_rm.py (rmscene + Pillow), run once per document through
// `uv run` in a subprocess with a timeout.
package render

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	paperloop "github.com/rahutchinson/paper-loop"
	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/state"
)

// Pinned Python dependencies for scripts/render_rm.py.
const (
	RmsceneVersion = "0.8.0"
	PillowVersion  = "13.0.0"
)

// ScriptName is the helper script the renderer runs.
const ScriptName = "render_rm.py"

// EmptyHash is Page.Hash for a page with no .rm file (nothing drawn on it):
// the sha256 of zero bytes.
var EmptyHash = hashBytes(nil)

// Renderer implements core.Renderer. The zero value is usable: every empty
// field falls back to a default when Render runs.
type Renderer struct {
	// Python is the command prefix that runs a Python interpreter with
	// rmscene and Pillow importable; the script path is appended. Default:
	// DefaultPython().
	Python []string
	// Script is the path to render_rm.py. Default: FindScript(ScriptName).
	Script string
	// Pdftoppm is the poppler pdftoppm binary. Default "pdftoppm".
	Pdftoppm string
	// Scale multiplies the 1404x1872 screen size of each PNG. Default 1.
	Scale float64
	// Timeout bounds one Render call (all subprocesses). Default 3 minutes.
	Timeout time.Duration
	// MaxArchiveBytes caps how much an archive may expand to. Default 512 MiB.
	MaxArchiveBytes int64
}

var _ core.Renderer = (*Renderer)(nil)

// New returns a Renderer with defaults filled in where they can be resolved
// now; Render resolves anything still missing.
func New() *Renderer {
	r := &Renderer{}
	r.fill()
	return r
}

func (r *Renderer) fill() {
	if len(r.Python) == 0 {
		r.Python = DefaultPython()
	}
	if r.Script == "" {
		r.Script, _ = ScriptPath()
	}
	if r.Pdftoppm == "" {
		r.Pdftoppm = "pdftoppm"
	}
	if r.Scale <= 0 {
		r.Scale = 1
	}
	if r.Timeout <= 0 {
		r.Timeout = 3 * time.Minute
	}
	if r.MaxArchiveBytes <= 0 {
		r.MaxArchiveBytes = 512 << 20
	}
}

// DefaultPython is `uv run` with the pinned rmscene and Pillow, in isolated
// mode (-I) because the script reads untrusted tablet files.
func DefaultPython() []string {
	return []string{
		UVPath(), "run", "--no-project", "--quiet",
		"--with", "rmscene==" + RmsceneVersion,
		"--with", "pillow==" + PillowVersion,
		"python", "-I",
	}
}

// UVPath finds uv on PATH or in ~/.local/bin, else returns "uv".
func UVPath() string {
	if p, err := exec.LookPath("uv"); err == nil {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".local", "bin", "uv")
		if fileExists(p) {
			return p
		}
	}
	return "uv"
}

// FindScript locates a helper script by name. It checks $PAPERLOOP_SCRIPTS,
// then scripts/ beside (or one level above) the executable, then scripts/ in
// the working directory and each of its parents.
func FindScript(name string) (string, error) {
	var dirs []string
	if d := os.Getenv("PAPERLOOP_SCRIPTS"); d != "" {
		dirs = append(dirs, d)
	}
	if exe, err := os.Executable(); err == nil {
		ed := filepath.Dir(exe)
		dirs = append(dirs, filepath.Join(ed, "scripts"), filepath.Join(ed, "..", "scripts"),
			filepath.Join(ed, "..", "share", "paper-loop", "scripts"))
	}
	if wd, err := os.Getwd(); err == nil {
		for d := wd; ; d = filepath.Dir(d) {
			dirs = append(dirs, filepath.Join(d, "scripts"))
			if filepath.Dir(d) == d {
				break
			}
		}
	}
	for _, d := range dirs {
		p := filepath.Join(d, name)
		if fileExists(p) {
			return filepath.Abs(p)
		}
	}
	return "", fmt.Errorf("render: %s not found (set PAPERLOOP_SCRIPTS)", name)
}

// ScriptPath returns render_rm.py: a copy on disk found by FindScript (so a
// checkout or $PAPERLOOP_SCRIPTS can override it), or else the copy built
// into the binary, written to the user cache dir.
func ScriptPath() (string, error) {
	if p, err := FindScript(ScriptName); err == nil {
		return p, nil
	}
	return writeEmbedded(ScriptName, paperloop.RenderScript)
}

// writeEmbedded writes b to <cache>/paperloop/scripts/name unless an
// identical copy is already there, and returns its path.
func writeEmbedded(name string, b []byte) (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	p := filepath.Join(dir, "paperloop", "scripts", name)
	if cur, err := os.ReadFile(p); err == nil && bytes.Equal(cur, b) {
		return p, nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", fmt.Errorf("render: writing built-in %s: %w", name, err)
	}
	if err := state.WriteFileAtomic(p, b, 0o644); err != nil {
		return "", fmt.Errorf("render: writing built-in %s: %w", name, err)
	}
	return p, nil
}

// PageError is one page that failed to render.
type PageError struct {
	Index int
	Err   string
}

// PartialError is returned with the pages that did render when some pages
// failed (for example a corrupt .rm). Callers that would rather process the
// good pages than retry forever can check for it with errors.As.
type PartialError struct {
	Failed []PageError
}

func (e *PartialError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "render: %d page(s) failed:", len(e.Failed))
	for _, f := range e.Failed {
		fmt.Fprintf(&b, " [%d] %s;", f.Index, f.Err)
	}
	return strings.TrimSuffix(b.String(), ";")
}

// pageJob is one page to draw.
type pageJob struct {
	index    int
	rm       string // "" when the page has no .rm
	pdfPage  int    // -1 when there is no PDF background
	out      string
	bg       string
	hash     string
	rotation int
}

// Render implements core.Renderer. downloaded is an .rmdoc/.zip archive, an
// unpacked directory, or a bare PDF. PNGs are written to outDir as
// <doc-name>-pNNN.png; temporary files are removed before returning.
func (r *Renderer) Render(ctx context.Context, downloaded string, doc core.Doc, outDir string) ([]core.Page, error) {
	if isImage(downloaded) {
		// A photo or scan from the local backend: the image itself is the
		// one inked page. No Python involved.
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return nil, err
		}
		return renderImage(downloaded, doc, outDir)
	}
	cfg := *r
	cfg.fill()
	if cfg.Script == "" {
		return nil, fmt.Errorf("render: %s not found (set PAPERLOOP_SCRIPTS or Renderer.Script)", ScriptName)
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp(outDir, ".render-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)

	st, err := os.Stat(downloaded)
	if err != nil {
		return nil, fmt.Errorf("render: %w", err)
	}
	root := downloaded
	if !st.IsDir() {
		switch {
		case isZip(downloaded):
			root = filepath.Join(work, "src")
			if err := unzip(downloaded, root, cfg.MaxArchiveBytes); err != nil {
				return nil, fmt.Errorf("render: %w", err)
			}
		case strings.EqualFold(filepath.Ext(downloaded), ".pdf"):
			root = filepath.Join(work, "src")
			if err := os.MkdirAll(root, 0o755); err != nil {
				return nil, err
			}
			if err := copyFile(downloaded, filepath.Join(root, "doc.pdf")); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("render: %s is not a directory, zip or pdf", downloaded)
		}
	}

	loc, err := locate(root, doc.ID)
	if err != nil {
		return nil, fmt.Errorf("render: %w", err)
	}
	jobs, err := cfg.plan(ctx, loc, work)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, nil
	}

	prefix := slug(doc.Name)
	for i := range jobs {
		jobs[i].out = filepath.Join(outDir, fmt.Sprintf("%s-p%03d.png", prefix, jobs[i].index+1))
		if jobs[i].pdfPage >= 0 && jobs[i].bg == "" {
			bg, err := cfg.pdfPage(ctx, loc.PDF, jobs[i].pdfPage, work)
			if err != nil {
				return nil, err
			}
			jobs[i].bg = bg
		}
	}

	results, err := cfg.runScript(ctx, jobs, work)
	if err != nil {
		return nil, err
	}

	var pages []core.Page
	var perr PartialError
	for i, j := range jobs {
		if res := results[i]; res.Error != nil {
			perr.Failed = append(perr.Failed, PageError{Index: j.index, Err: *res.Error})
			continue
		}
		pages = append(pages, core.Page{DocName: doc.Name, Index: j.index, PNG: j.out, Hash: j.hash})
	}
	if len(perr.Failed) > 0 {
		return pages, &perr
	}
	return pages, nil
}

// plan lists the pages to render in display order with their hashes.
func (r *Renderer) plan(ctx context.Context, loc located, work string) ([]pageJob, error) {
	var jobs []pageJob
	add := func(rm string, pdfPage, rotation int) error {
		j := pageJob{index: len(jobs), rm: rm, pdfPage: pdfPage, hash: EmptyHash, rotation: rotation}
		if rm != "" {
			b, err := os.ReadFile(rm)
			if err != nil {
				return fmt.Errorf("render: %w", err)
			}
			j.hash = hashBytes(b)
		}
		jobs = append(jobs, j)
		return nil
	}

	switch {
	case loc.Content != nil:
		rot := 0
		if loc.Content.Orientation == "landscape" && loc.PDF == "" {
			rot = 90
		}
		for _, p := range loc.Content.Pages {
			rm := filepath.Join(loc.Dir, loc.ID, p.ID+".rm")
			if !fileExists(rm) {
				rm = ""
			}
			pdfPage := p.PDFPage
			if loc.PDF == "" {
				pdfPage = -1
			}
			if err := add(rm, pdfPage, rot); err != nil {
				return nil, err
			}
		}
	case len(loc.LooseRM) > 0:
		for i, rm := range loc.LooseRM {
			pdfPage := -1
			if loc.PDF != "" {
				pdfPage = i
			}
			if err := add(rm, pdfPage, 0); err != nil {
				return nil, err
			}
		}
	case loc.PDF != "":
		// A plain PDF with no annotations: render every page.
		bgs, err := r.pdfAll(ctx, loc.PDF, work)
		if err != nil {
			return nil, err
		}
		for i, bg := range bgs {
			if err := add("", i, 0); err != nil {
				return nil, err
			}
			jobs[len(jobs)-1].bg = bg
		}
	}
	return jobs, nil
}

// bgLongSide is the long side PDF backgrounds are rasterised at: the
// largest supported screen (Paper Pro, 2160 px). render_rm.py fits the
// background to the page size each .rm file stores, so this only needs to
// be at least that big; rM2 pages are downscaled from it.
const bgLongSide = "2160"

// pdfPage rasterises one 0-based PDF page, long side bgLongSide px.
func (r *Renderer) pdfPage(ctx context.Context, pdf string, page int, work string) (string, error) {
	prefix := filepath.Join(work, fmt.Sprintf("bg-%04d", page))
	n := strconv.Itoa(page + 1)
	cmd := exec.CommandContext(ctx, r.Pdftoppm, "-f", n, "-l", n, "-png", "-singlefile",
		"-scale-to", bgLongSide, pdf, prefix)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("render: pdftoppm page %d: %w: %s", page+1, err, bytes.TrimSpace(out))
	}
	return prefix + ".png", nil
}

var bgNum = regexp.MustCompile(`-(\d+)\.png$`)

// pdfAll rasterises every PDF page and returns the PNGs in page order.
func (r *Renderer) pdfAll(ctx context.Context, pdf, work string) ([]string, error) {
	dir := filepath.Join(work, "all")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, r.Pdftoppm, "-png", "-scale-to", bgLongSide, pdf, filepath.Join(dir, "p"))
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("render: pdftoppm: %w: %s", err, bytes.TrimSpace(out))
	}
	files, _ := filepath.Glob(filepath.Join(dir, "p-*.png"))
	num := func(s string) int {
		m := bgNum.FindStringSubmatch(s)
		if m == nil {
			return 0
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	sort.Slice(files, func(a, b int) bool { return num(files[a]) < num(files[b]) })
	return files, nil
}

type scriptPage struct {
	RM         *string `json:"rm"`
	Out        string  `json:"out"`
	Background *string `json:"background"`
	Rotate     int     `json:"rotate,omitempty"`
}

type scriptResult struct {
	Out     string  `json:"out"`
	Strokes int     `json:"strokes"`
	Width   int     `json:"width"`
	Height  int     `json:"height"`
	Error   *string `json:"error"`
}

func (r *Renderer) runScript(ctx context.Context, jobs []pageJob, work string) ([]scriptResult, error) {
	in := struct {
		Scale float64      `json:"scale"`
		Pages []scriptPage `json:"pages"`
	}{Scale: r.Scale}
	for _, j := range jobs {
		sp := scriptPage{Out: j.out, Rotate: j.rotation}
		if j.rm != "" {
			rm := j.rm
			sp.RM = &rm
		}
		if j.bg != "" {
			bg := j.bg
			sp.Background = &bg
		}
		in.Pages = append(in.Pages, sp)
	}
	job, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	args := append(append([]string{}, r.Python[1:]...), r.Script)
	cmd := exec.CommandContext(ctx, r.Python[0], args...)
	cmd.Dir = work
	cmd.Stdin = bytes.NewReader(job)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("render: %s: %w", ScriptName, ctx.Err())
		}
		return nil, fmt.Errorf("render: %s: %w: %s", ScriptName, err, tail(stderr.String(), 2000))
	}
	var out struct {
		Pages []scriptResult `json:"pages"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return nil, fmt.Errorf("render: %s output: %w: %s", ScriptName, err, tail(stdout.String(), 500))
	}
	if len(out.Pages) != len(jobs) {
		return nil, fmt.Errorf("render: %s returned %d pages, want %d", ScriptName, len(out.Pages), len(jobs))
	}
	return out.Pages, nil
}

// isImage reports whether path is a .png/.jpg/.jpeg file.
func isImage(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg":
		return true
	}
	return false
}

// renderImage copies a photo/scan to outDir as page 1. Its hash is the hash
// of the image bytes, so replacing the photo counts as a changed page.
func renderImage(src string, doc core.Doc, outDir string) ([]core.Page, error) {
	raw, err := os.ReadFile(src)
	if err != nil {
		return nil, fmt.Errorf("render: %w", err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("render: %s is empty", src)
	}
	out := filepath.Join(outDir, fmt.Sprintf("%s-p001%s", slug(doc.Name), strings.ToLower(filepath.Ext(src))))
	if err := os.WriteFile(out, raw, 0o644); err != nil {
		return nil, err
	}
	return []core.Page{{DocName: doc.Name, Index: 0, PNG: out, Hash: hashBytes(raw)}}, nil
}

func hashBytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// slug makes a doc name safe as a file-name prefix.
func slug(name string) string {
	s := strings.Trim(unsafeName.ReplaceAllString(name, "_"), "._")
	if len(s) > 60 {
		s = s[:60]
	}
	if s == "" {
		return "page"
	}
	return s
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}

// HashFile returns the page hash Render would compute for an .rm file, so
// callers can check for changes without rendering. A missing file hashes to
// EmptyHash, matching a page with nothing drawn on it.
func HashFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return EmptyHash, nil
		}
		return "", err
	}
	return hashBytes(b), nil
}
