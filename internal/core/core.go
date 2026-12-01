// Package core holds the shared types and interfaces every other package
// codes against. Packages depend on core, never on each other, except
// cmd/paperloop and internal/flows which wire them together.
package core

import (
	"context"
	"time"
)

// FolderSketches is the tablet folder the sketch flow watches.
const FolderSketches = "/Sketches"

// Doc is one document or notebook on the tablet as the sync backend sees it.
type Doc struct {
	ID       string    // backend's stable id (rmapi uuid, or a path for the local backend)
	Name     string    // visible name, no extension
	Folder   string    // tablet folder path, e.g. "/Sketches"
	Modified time.Time // last-modified time reported by the backend
	// Coarse is set by a backend whose Modified cannot tell edits apart
	// (legacy rmapi "ls -l" prints minutes). Such docs are downloaded every
	// pass and keyed by page content instead.
	Coarse bool
	Kind   string // "notebook" or "pdf" (or "epub")
}

// Backend moves files between this machine and the tablet. Implementations:
// rmapi (sync A: reMarkable cloud; sync B: rmfakecloud via RMAPI_HOST) and
// local (a plain directory tree, for tests and running without a tablet).
type Backend interface {
	Name() string
	// List returns every document directly inside folder.
	List(ctx context.Context, folder string) ([]Doc, error)
	// Download fetches doc into a fresh directory under destDir and returns
	// the path of the downloaded archive or directory (an .rmdoc/.zip, or an
	// unpacked dir containing <page-uuid>.rm files, a .content file, and for
	// annotated PDFs the original .pdf).
	Download(ctx context.Context, doc Doc, destDir string) (string, error)
	// Upload puts a local PDF (or EPUB) into folder, creating the folder if
	// missing. If a doc with the same visible name exists it is replaced.
	Upload(ctx context.Context, localPath, folder string) error
}

// Page is one rendered page ready for Claude.
type Page struct {
	DocName string
	Index   int    // 0-based page index in the doc
	PNG     string // path to a PNG of this page (strokes over any PDF background)
	Hash    string // content hash of the source .rm page, used to skip unchanged pages
}

// Renderer turns a downloaded doc (Backend.Download output) into page PNGs.
type Renderer interface {
	Render(ctx context.Context, downloaded string, doc Doc, outDir string) ([]Page, error)
}

// SketchResult is Claude's reading of a dimensioned sketch.
type SketchResult struct {
	PartName  string `json:"part_name"` // snake_case
	Summary   string `json:"summary"`   // what it understood, dims it read, assumptions
	Build123d string `json:"build123d"` // complete Python script; writes <part_name>.step and an SVG/PNG view into $OUT_DIR
	Questions string `json:"questions"` // anything ambiguous, empty if none
	// Final is set from markup on a rev drawing: the FINAL box was ticked (or wrote
	// "final"), so this rev is filed as finished instead of revised.
	Final bool `json:"final,omitempty"`
	// Sheet is the printed text of the rev sheet made from this result
	// (pdf.Doc.Text), saved in the rev record so a markup read can tell
	// print from ink. Set by the flow, never by Claude.
	Sheet string `json:"sheet,omitempty"`
}

// Vision is the Claude step. Implementations: Anthropic Messages API, and a
// stub that returns canned results (tests, --dry-run).
type Vision interface {
	ReadSketch(ctx context.Context, pages []Page) (SketchResult, error)
}

// Event types paper-loop sends to the integration.
const (
	EventReady = "ready" // a result is ready (a new drawing, a finished part), files attached
	EventAlert = "alert" // paper-loop needs attention
)

// Event is one thing paper-loop reports to the outside world through the
// integration webhook (see docs/integration.md for the wire format).
type Event struct {
	Type   string       `json:"type"`
	Title  string       `json:"title"`
	Body   string       `json:"body,omitempty"` // markdown
	Tags   []string     `json:"tags,omitempty"`
	Quiet  bool         `json:"quiet,omitempty"` // hint: record it, no notification
	Source *EventSource `json:"source,omitempty"`
	// Files are local paths, sent as multipart attachments (not JSON).
	Files []string `json:"-"`
}

// EventSource is where on paper an event came from.
type EventSource struct {
	Flow string `json:"flow"`           // sketch
	Doc  string `json:"doc"`            // document name on the tablet
	Page int    `json:"page,omitempty"` // 1-based, 0 = whole doc
}

// Integration is where paper-loop reports what it made. Implementations:
// sources.Webhook (HTTP, the documented contract) and sources.Log (no
// integration: events go to a local JSONL file).
type Integration interface {
	Send(ctx context.Context, ev Event) (link string, err error)
}

// State remembers what has already been processed so flows are idempotent.
type State interface {
	Seen(key string) bool
	Mark(key string) error
}

// Clock lets tests pin "today".
type Clock func() time.Time
