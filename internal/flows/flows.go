// Package flows wires the slices together into the sketch loop:
//
//   - a dimensioned sketch in /Sketches becomes a build123d model (STEP,
//     STL) and a drawing sheet, "<name> rev A", uploaded next to it;
//   - ink on the newest rev sheet makes the next rev;
//   - ticking FINAL on a rev files the part as finished.
//
// The flow is idempotent through core.State: a document version that was
// processed is skipped. Failures are logged and posted to the integration
// as an "alert" event at most once per document version.
package flows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rahutchinson/paper-loop/internal/cad"
	"github.com/rahutchinson/paper-loop/internal/catalog"
	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/pdf"
	"github.com/rahutchinson/paper-loop/internal/render"
	"github.com/rahutchinson/paper-loop/internal/state"
	"github.com/rahutchinson/paper-loop/internal/vision"
)

// CADRunner runs a build123d script (cad.Runner in production).
type CADRunner interface {
	Run(ctx context.Context, script, partName string) (*cad.Result, error)
}

// SketchReviser is the optional retry hook of a Vision (vision.Claude and
// vision.Stub implement it): it gets the failed result plus run feedback.
type SketchReviser interface {
	ReviseSketch(ctx context.Context, pages []core.Page, prev core.SketchResult, feedback string) (core.SketchResult, error)
}

// Deps is everything the flows need. Backend, Renderer, Vision,
// Integration and State are required; the rest have defaults.
type Deps struct {
	// DryRun keeps the run from leaving anything a later real run would
	// act on: no cached results, rev files under WorkDir/dry-run/ instead
	// of WorkDir/sketch/out/, and a FINAL tick files copies under
	// WorkDir/dry-run/finished/ instead of moving the real files.
	DryRun   bool
	Backend  core.Backend
	Renderer core.Renderer
	Vision   core.Vision
	// Integration receives every event (results, alerts).
	Integration core.Integration
	State       core.State
	CAD         CADRunner

	WorkDir  string         // scratch; default os.TempDir()/paperloop
	PDF      pdf.Options    // page geometry for generated PDFs
	Clock    core.Clock     // default time.Now
	Location *time.Location // default time.Local
	Logf     func(format string, args ...any)

	FinishedDir string // finished CAD parts (<dir>/<model>/); "" keeps files in the work dir

	// MaxAttempts bounds how many passes retry a document whose processing
	// failed (for a reason that is not a dependency outage) before it is
	// given up on until it changes again. Default 3. Outages (connection
	// errors, timeouts, 5xx/429 from the integration or Claude) never
	// use up attempts; they are retried with backoff until they work.
	MaxAttempts int
	// RetryBackoff is the wait before a failed document is tried again; it
	// doubles per consecutive failure up to 30 minutes. Default 1 minute;
	// negative disables backoff (tests).
	RetryBackoff time.Duration

	// PassLock, when set, is held for every flow pass so several paperloop
	// processes sharing one state file (watch + CLI commands) never run
	// passes, or rmapi, at the same time.
	// *state.File implements it.
	PassLock PassLocker

	// Catalog, when set, tracks every tablet doc and decides what is
	// downloaded: only docs whose listing changed since their last download,
	// that are not ignored and not waiting out a retry (kept across
	// restarts). nil falls back to the state file alone.
	Catalog *catalog.DB
	// MaxDownloads caps document downloads per flow pass so a bug can never
	// flood the cloud; the rest wait for the next pass. Default 10;
	// negative disables.
	MaxDownloads int
}

// PassLocker is an inter-process lock held for one flow pass.
type PassLocker interface {
	LockPass(ctx context.Context) (unlock func(), err error)
}

// maxBackoff caps RetryBackoff doubling.
const maxBackoff = 30 * time.Minute

// Flows runs the flows. Methods are safe for concurrent use; passes are
// serialised (one document at a time, one state file).
type Flows struct {
	d  Deps
	mu sync.Mutex

	// In-memory retry backoff per document version (DocKey).
	retryAt map[string]time.Time
	fails   map[string]int

	passDownloads int // downloads admitted this pass (MaxDownloads)
	capAlerted    bool
}

// New checks deps and fills defaults.
func New(d Deps) (*Flows, error) {
	var missing []string
	if d.Backend == nil {
		missing = append(missing, "Backend")
	}
	if d.Renderer == nil {
		missing = append(missing, "Renderer")
	}
	if d.Vision == nil {
		missing = append(missing, "Vision")
	}
	if d.Integration == nil {
		missing = append(missing, "Integration")
	}
	if d.State == nil {
		missing = append(missing, "State")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("flows: missing deps: %s", strings.Join(missing, ", "))
	}
	if d.WorkDir == "" {
		d.WorkDir = filepath.Join(os.TempDir(), "paperloop")
	}
	if d.Clock == nil {
		d.Clock = time.Now
	}
	if d.Location == nil {
		d.Location = time.Local
	}
	if d.Logf == nil {
		d.Logf = log.Printf
	}
	if d.MaxDownloads == 0 {
		d.MaxDownloads = 10
	}
	if d.MaxAttempts <= 0 {
		d.MaxAttempts = 3
	}
	if d.PDF.Location == nil {
		d.PDF.Location = d.Location
	}
	if d.RetryBackoff == 0 {
		d.RetryBackoff = time.Minute
	}
	return &Flows{d: d, retryAt: map[string]time.Time{}, fails: map[string]int{}}, nil
}

// begin starts a pass: the in-process mutex, then the inter-process pass
// lock, then any alerts that could not be posted earlier.
func (f *Flows) begin(ctx context.Context) (func(), error) {
	f.mu.Lock()
	release := f.mu.Unlock
	if f.d.PassLock != nil {
		unlock, err := f.d.PassLock.LockPass(ctx)
		if err != nil {
			f.mu.Unlock()
			return nil, err
		}
		release = func() { unlock(); f.mu.Unlock() }
	}
	f.passDownloads, f.capAlerted = 0, false
	f.flushAlerts(ctx)
	f.pruneCache()
	return release, nil
}

// Deps returns the effective dependencies.
func (f *Flows) Deps() Deps { return f.d }

func (f *Flows) now() time.Time { return f.d.Clock().In(f.d.Location) }

func (f *Flows) logf(format string, args ...any) { f.d.Logf(format, args...) }

// Summary reports what one flow pass did.
type Summary struct {
	Flow      string
	Docs      []string // documents processed (changed) this pass
	Unchanged int      // documents skipped as already processed
	Deferred  int      // failed documents waiting out their retry backoff
	Pages     int      // pages sent to Claude
	Actions   []string // events sent, uploads, ... one line each
	Errors    []error  // per-document failures (already logged/alerted)
}

func (s *Summary) act(format string, args ...any) {
	s.Actions = append(s.Actions, fmt.Sprintf(format, args...))
}

// Err joins the per-document errors.
func (s Summary) Err() error { return errors.Join(s.Errors...) }

func (s Summary) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d doc(s) processed, %d unchanged, %d page(s) to Claude, %d action(s), %d error(s)",
		s.Flow, len(s.Docs), s.Unchanged, s.Pages, len(s.Actions), len(s.Errors))
	if s.Deferred > 0 {
		fmt.Fprintf(&b, ", %d deferred (retry backoff)", s.Deferred)
	}
	for _, a := range s.Actions {
		fmt.Fprintf(&b, "\n  - %s", a)
	}
	for _, e := range s.Errors {
		fmt.Fprintf(&b, "\n  ! %v", e)
	}
	return b.String()
}

// finalError marks a failure that retrying the same document version will
// not fix (Claude refused, the CAD retry failed too, ...). The document is
// marked processed after alerting so it is not retried every pass.
type finalError struct{ err error }

func (e finalError) Error() string { return e.err.Error() }
func (e finalError) Unwrap() error { return e.err }

func final(err error) error {
	if err == nil {
		return nil
	}
	return finalError{err}
}

func isFinal(err error) bool {
	var fe finalError
	return errors.As(err, &fe) || errors.Is(err, vision.ErrRefusal) || errors.Is(err, vision.ErrTruncated)
}

// isTransient reports whether err means a dependency is down or overloaded
// (connection error, timeout, 5xx/429 from the integration or Claude,
// context cancellation) rather than something wrong with the document.
// A joined error is transient only if every part is.
func isTransient(err error) bool {
	if err == nil || isFinal(err) {
		return false
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		errs := j.Unwrap()
		if len(errs) == 0 {
			return false
		}
		for _, e := range errs {
			if !isTransient(e) {
				return false
			}
		}
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var tmp interface{ Temporary() bool }
	if errors.As(err, &tmp) && tmp.Temporary() {
		return true
	}
	var ne net.Error // includes *url.Error: any HTTP transport failure
	if errors.As(err, &ne) {
		return true
	}
	return false
}

// deferred reports whether the document version bk is waiting out a
// retry backoff.
func (f *Flows) deferred(bk string) bool {
	t, ok := f.retryAt[bk]
	return ok && f.now().Before(t)
}

func (f *Flows) backoff(bk string, persisted int) time.Time {
	if f.d.RetryBackoff < 0 {
		return time.Time{}
	}
	n := max(f.fails[bk], persisted)
	f.fails[bk] = n + 1
	d := f.d.RetryBackoff
	for i := 0; i < n && d < maxBackoff; i++ {
		d *= 2
	}
	if d > maxBackoff {
		d = maxBackoff
	}
	f.retryAt[bk] = f.now().Add(d)
	return f.retryAt[bk]
}

func (f *Flows) succeeded(bk string) {
	delete(f.retryAt, bk)
	delete(f.fails, bk)
}

// docFailed handles a failed document: log, alert once per doc version, and
// mark it processed (key dk) when the failure is final or attempts are used
// up. bk is the backoff key (the listing's DocKey). A failure caused by
// shutdown (ctx done) is only logged. Outages never use up attempts.
func (f *Flows) docFailed(ctx context.Context, scope string, doc core.Doc, dk, bk string, err error, sum *Summary) {
	sum.Errors = append(sum.Errors, fmt.Errorf("%s %q: %w", scope, doc.Name, err))
	f.logf("paperloop: %s %q failed: %v", scope, doc.Name, err)
	if ctx.Err() != nil {
		return // shutting down; the next run picks it up
	}
	persisted := 0
	if f.d.Catalog != nil {
		persisted = f.d.Catalog.Fails(ctx, scope, doc.ID)
	}
	retry := f.backoff(bk, persisted)
	transient := isTransient(err)
	giveUp := isFinal(err)
	attempt := 0
	if !transient && !giveUp {
		for attempt = 1; attempt <= f.d.MaxAttempts; attempt++ {
			k := state.Key(dk, "try", fmt.Sprint(attempt))
			if !f.d.State.Seen(k) {
				f.mark(k)
				break
			}
		}
		giveUp = attempt >= f.d.MaxAttempts
	}
	title := fmt.Sprintf("paper-loop: %s %q failed", scope, doc.Name)
	if giveUp {
		f.alert(ctx, state.Key("alert", dk, "gave-up"), title, err,
			"Given up on this version: not retried until the document changes on the tablet.")
		f.logf("paperloop: %s %q: giving up on this version (attempt %d); it is retried when it changes", scope, doc.Name, attempt)
		f.mark(dk)
		f.succeeded(bk)
		f.catDone(ctx, scope, doc, true, "gave up: "+oneLine(err.Error(), 200))
		return
	}
	if f.d.Catalog != nil {
		if cerr := f.d.Catalog.Failed(ctx, scope, doc, true, err, retry); cerr != nil {
			f.logf("paperloop: catalog: %v", cerr)
		}
	}
	next := "Will be retried on the next sync pass."
	if transient {
		next = "A service looks down or overloaded; retried with backoff until it works (no attempts used up)."
	}
	f.alert(ctx, state.Key("alert", dk), title, err, next)
}

// present records a folder listing in the catalog (docs that went missing
// are marked gone).
func (f *Flows) present(ctx context.Context, folder string, docs []core.Doc) {
	if f.d.Catalog == nil {
		return
	}
	if err := f.d.Catalog.Present(ctx, folder, docs); err != nil {
		f.logf("paperloop: catalog: %v", err)
	}
}

// admit decides whether doc is downloaded and processed this pass. It
// returns false, counting the skip in sum, when the doc is unchanged,
// ignored, waiting out a retry, or over the pass's download cap.
func (f *Flows) admit(ctx context.Context, scope string, doc core.Doc, bk string, coarse bool, sum *Summary) bool {
	force := false
	if c := f.d.Catalog; c != nil {
		dec, err := c.Decide(ctx, scope, doc, coarse)
		switch {
		case err != nil:
			f.logf("paperloop: catalog: %v (falling back to the state file)", err)
		case dec.Why == "resync":
			force = true
			f.logf("paperloop: %s %q: resync requested", scope, doc.Name)
		case !dec.Fetch:
			if strings.HasPrefix(dec.Why, "retry") {
				sum.Deferred++
			} else {
				sum.Unchanged++
			}
			return false
		}
	}
	if !force && !coarse && f.d.State.Seen(bk) {
		// Processed before the catalog knew it: record it, no download.
		f.catDone(ctx, scope, doc, false, "processed")
		sum.Unchanged++
		return false
	}
	if !force && f.deferred(bk) {
		sum.Deferred++
		return false
	}
	if f.d.MaxDownloads > 0 && f.passDownloads >= f.d.MaxDownloads {
		sum.Deferred++
		if !f.capAlerted {
			f.capAlerted = true
			f.logf("paperloop: download cap (%d per pass) reached; %s %q and the rest wait for the next pass", f.d.MaxDownloads, scope, doc.Name)
			f.alert(ctx, state.Key("alert", "download-cap", f.now().Format("2006-01-02")),
				"paper-loop: download cap reached", fmt.Errorf("more than %d documents wanted downloading in one pass", f.d.MaxDownloads),
				"The rest wait for the next pass. If this repeats, something is re-downloading documents that did not change: check `paperloop docs`.")
		}
		return false
	}
	f.passDownloads++
	return true
}

// settle records the outcome of an admitted doc (see admit).
func (f *Flows) settle(ctx context.Context, scope string, doc core.Doc, dk, bk string, err error, sum *Summary) {
	switch {
	case errors.Is(err, errUnchanged):
		sum.Unchanged++
		f.catDone(ctx, scope, doc, true, "unchanged")
	case err != nil:
		f.docFailed(ctx, scope, doc, dk, bk, err, sum)
	default:
		f.succeeded(bk)
		f.mark(dk)
		f.catDone(ctx, scope, doc, true, "processed")
	}
}

func (f *Flows) catDone(ctx context.Context, scope string, doc core.Doc, downloaded bool, result string) {
	if f.d.Catalog == nil {
		return
	}
	if err := f.d.Catalog.Done(ctx, scope, doc, downloaded, result); err != nil {
		f.logf("paperloop: catalog: %v", err)
	}
}

// pendingAlert is an alert the integration did not take; it is re-sent each pass.
type pendingAlert struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	Body  string `json:"body"`
}

func (f *Flows) pendingPath() string { return filepath.Join(f.d.WorkDir, "pending-alerts.json") }

func (f *Flows) loadPending() []pendingAlert {
	var ps []pendingAlert
	if b, err := os.ReadFile(f.pendingPath()); err == nil {
		json.Unmarshal(b, &ps)
	}
	return ps
}

func (f *Flows) savePending(ps []pendingAlert) {
	if len(ps) == 0 {
		os.Remove(f.pendingPath())
		return
	}
	b, _ := json.MarshalIndent(ps, "", "  ")
	if err := state.WriteFileAtomic(f.pendingPath(), b, 0o600); err != nil {
		f.logf("paperloop: saving pending alerts: %v", err)
	}
}

// alert sends an alert event unless key was already alerted. If the
// integration is down the alert is kept in WorkDir and re-sent at the start
// of each pass.
func (f *Flows) alert(ctx context.Context, key, title string, err error, next string) {
	if f.d.State.Seen(key) {
		return
	}
	ps := f.loadPending()
	for _, p := range ps {
		if p.Key == key {
			return
		}
	}
	body := "```\n" + oneLine(err.Error(), 3000) + "\n```\n\n" + next
	if _, perr := f.d.Integration.Send(ctx, core.Event{Type: core.EventAlert, Title: title, Body: body, Tags: []string{"paper-loop"}}); perr != nil {
		f.logf("paperloop: could not post alert %q (kept, re-sent next pass): %v", title, perr)
		f.savePending(append(ps, pendingAlert{Key: key, Title: title, Body: body}))
		return
	}
	f.mark(key)
}

// flushAlerts re-sends alerts the integration did not take earlier.
func (f *Flows) flushAlerts(ctx context.Context) {
	ps := f.loadPending()
	if len(ps) == 0 {
		return
	}
	var keep []pendingAlert
	for _, p := range ps {
		if f.d.State.Seen(p.Key) {
			continue
		}
		if _, err := f.d.Integration.Send(ctx, core.Event{Type: core.EventAlert, Title: p.Title, Body: p.Body, Tags: []string{"paper-loop"}}); err != nil {
			keep = append(keep, p)
			continue
		}
		f.mark(p.Key)
	}
	f.savePending(keep)
}

// cacheDir holds Claude results keyed by the exact pages they read, so a
// retry after a routing/CAD failure does not ask (and pay) Claude again,
// and gets the same items back.
// outDir is where each rev's drawing, record and CAD files are written.
// A dry run writes to its own folder, so nothing it makes is mistaken for
// a real rev later.
func (f *Flows) outDir() string {
	if f.d.DryRun {
		return filepath.Join(f.d.WorkDir, "dry-run", "sketch", "out")
	}
	return f.realOutDir()
}

func (f *Flows) realOutDir() string { return filepath.Join(f.d.WorkDir, "sketch", "out") }

// readDirs is where earlier revs are looked up: a dry run sees its own
// output first, then the real revs.
func (f *Flows) readDirs() []string {
	if f.d.DryRun {
		return []string{f.outDir(), f.realOutDir()}
	}
	return []string{f.realOutDir()}
}

// finishedDir is where finished parts are filed; a dry run files copies
// under its own folder and leaves the real files where they are.
func (f *Flows) finishedDir() string {
	if f.d.DryRun && f.d.FinishedDir != "" {
		return filepath.Join(f.d.WorkDir, "dry-run", "finished")
	}
	return f.d.FinishedDir
}

func (f *Flows) cacheDir() string { return filepath.Join(f.d.WorkDir, "cache") }

func (f *Flows) cachePath(kind, docID string, pages []core.Page) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%s\n", kind, docID)
	for _, p := range pages {
		fmt.Fprintf(h, "%d:%s\n", p.Index, p.Hash)
	}
	return filepath.Join(f.cacheDir(), kind+"-"+hex.EncodeToString(h.Sum(nil))[:32]+".json")
}

func (f *Flows) cacheGet(path string, v any) bool {
	if f.d.DryRun {
		return false
	}
	b, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(b, v) == nil
}

func (f *Flows) cachePut(path string, v any) {
	if f.d.DryRun {
		return
	}
	b, err := json.Marshal(v)
	if err == nil {
		err = state.WriteFileAtomic(path, b, 0o600)
	}
	if err != nil {
		f.logf("paperloop: cache %s: %v", path, err)
	}
}

// pruneCache drops cached results older than two weeks.
func (f *Flows) pruneCache() {
	ents, err := os.ReadDir(f.cacheDir())
	if err != nil {
		return
	}
	cut := time.Now().Add(-14 * 24 * time.Hour)
	for _, e := range ents {
		if info, err := e.Info(); err == nil && info.ModTime().Before(cut) {
			os.Remove(filepath.Join(f.cacheDir(), e.Name()))
		}
	}
}

// coarseTime reports whether a doc's Modified cannot tell edits apart: the
// backend said so (legacy rmapi "ls -l"), or it is unknown. Such docs are
// always downloaded and keyed by their page content instead. A precise time
// that happens to fall on a whole minute is NOT coarse: an uploaded PDF can
// carry a modified time of exactly 12:00:00Z, and guessing from the value
// would have it downloaded again on every pass until the cloud pushes back
// (401s and stalled downloads).
func coarseTime(doc core.Doc) bool {
	return doc.Coarse || doc.Modified.IsZero()
}

// contentKey is the document key used for coarse-time documents.
func contentKey(scope string, doc core.Doc, pages []core.Page) string {
	h := sha256.New()
	for _, p := range pages {
		fmt.Fprintf(h, "%d:%s\n", p.Index, p.Hash)
	}
	return scope + ":doc:" + doc.ID + "#content:" + hex.EncodeToString(h.Sum(nil))[:32]
}

// errUnchanged is returned by a document processor when a coarse-time doc
// turned out to be unchanged after download.
var errUnchanged = errors.New("unchanged")

// mark records key, logging (not failing) on a state write error.
func (f *Flows) mark(key string) {
	if err := f.d.State.Mark(key); err != nil {
		f.logf("paperloop: state: %v", err)
	}
}

// scratch makes a fresh directory under WorkDir/<scope>.
func (f *Flows) scratch(scope string) (string, error) {
	base := filepath.Join(f.d.WorkDir, scope)
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", err
	}
	return os.MkdirTemp(base, "run-")
}

func oneLine(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

// Sync runs one pass of the sketch flow.
func (f *Flows) Sync(ctx context.Context) ([]Summary, error) {
	s, err := f.Sketch(ctx)
	if err != nil {
		err = fmt.Errorf("%s: %w", s.Flow, err)
	}
	return []Summary{s}, err
}

// fetchPages downloads and renders doc. A render PartialError is returned
// separately alongside the pages that did render.
func (f *Flows) fetchPages(ctx context.Context, doc core.Doc, work string) ([]core.Page, error, error) {
	dl, err := f.d.Backend.Download(ctx, doc, filepath.Join(work, "dl"))
	if err != nil {
		return nil, nil, fmt.Errorf("download: %w", err)
	}
	pages, err := f.d.Renderer.Render(ctx, dl, doc, filepath.Join(work, "pages"))
	var pe *render.PartialError
	if errors.As(err, &pe) {
		f.logf("paperloop: %q: %v (continuing with %d page(s))", doc.Name, err, len(pages))
		return pages, fmt.Errorf("render: %w", err), nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("render: %w", err)
	}
	return pages, nil, nil
}
