// Package core holds shared types; only cmd/paperloop and internal/flows wire packages together.
package core

import (
	"context"
	"time"
)

const FolderSketches = "/Sketches"

type Doc struct {
	ID       string    // backend's stable id (rmapi uuid, or a path for the local backend)
	Name     string    // visible name, no extension
	Folder   string    // tablet folder path, e.g. "/Sketches"
	Modified time.Time // last-modified time reported by the backend
	// Coarse: Modified can't tell edits apart (legacy rmapi "ls -l"), so key by page content.
	Coarse bool
	Kind   string // "notebook" or "pdf" (or "epub")
}

type Backend interface {
	Name() string
	List(ctx context.Context, folder string) ([]Doc, error)
	// Download returns an .rmdoc/.zip or an unpacked dir (<page>.rm, .content, any .pdf).
	Download(ctx context.Context, doc Doc, destDir string) (string, error)
	// Upload creates folder if missing and replaces a doc with the same name.
	Upload(ctx context.Context, localPath, folder string) error
}

type Page struct {
	DocName string
	Index   int    // 0-based page index in the doc
	PNG     string // path to a PNG of this page (strokes over any PDF background)
	Hash    string // content hash of the source .rm page, used to skip unchanged pages
}

type Renderer interface {
	Render(ctx context.Context, downloaded string, doc Doc, outDir string) ([]Page, error)
}

type SketchResult struct {
	PartName  string `json:"part_name"` // snake_case
	Summary   string `json:"summary"`   // what it understood, dims it read, assumptions
	Build123d string `json:"build123d"` // complete Python script; writes <part_name>.step and an SVG/PNG view into $OUT_DIR
	Questions string `json:"questions"` // anything ambiguous, empty if none
	// Final: FINAL was ticked on the rev, so file it instead of revising.
	Final bool `json:"final,omitempty"`
	// Sheet is the rev sheet's printed text, so a markup read can tell print from ink. Set by the flow.
	Sheet string `json:"sheet,omitempty"`
}

type Vision interface {
	ReadSketch(ctx context.Context, pages []Page) (SketchResult, error)
}

const (
	EventReady = "ready" // a result is ready (a new drawing, a finished part), files attached
	EventAlert = "alert" // paper-loop needs attention
)

// Event wire format: docs/integration.md.
type Event struct {
	Type   string       `json:"type"`
	Title  string       `json:"title"`
	Body   string       `json:"body,omitempty"` // markdown
	Tags   []string     `json:"tags,omitempty"`
	Quiet  bool         `json:"quiet,omitempty"` // hint: record it, no notification
	Source *EventSource `json:"source,omitempty"`
	// Files are local paths, sent as multipart attachments.
	Files []string `json:"-"`
}

type EventSource struct {
	Flow string `json:"flow"`           // sketch
	Doc  string `json:"doc"`            // document name on the tablet
	Page int    `json:"page,omitempty"` // 1-based, 0 = whole doc
}

type Integration interface {
	Send(ctx context.Context, ev Event) (link string, err error)
}

type State interface {
	Seen(key string) bool
	Mark(key string) error
}

type Clock func() time.Time
