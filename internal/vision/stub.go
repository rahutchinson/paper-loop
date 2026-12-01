package vision

import (
	"context"
	"sync"

	"github.com/rahutchinson/paper-loop/internal/core"
)

// StubCall records one call to the stub.
type StubCall struct {
	Method string // "ReadSketch", "ReviseSketch", "ReviseFromMarkup"
	Pages  []core.Page
}

// Stub is a deterministic core.Vision for tests and --dry-run. With no
// override it returns a canned result: no network, no randomness.
type Stub struct {
	Sketch *core.SketchResult // override; nil means CannedSketch
	Err    error              // returned by every call when set
	mu     sync.Mutex
	calls  []StubCall
}

var _ core.Vision = (*Stub)(nil)

// NewStub returns a stub with canned output.
func NewStub() *Stub { return &Stub{} }

// Calls returns a copy of the calls made so far.
func (s *Stub) Calls() []StubCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]StubCall(nil), s.calls...)
}

func (s *Stub) record(method string, pages []core.Page) {
	s.mu.Lock()
	s.calls = append(s.calls, StubCall{Method: method, Pages: append([]core.Page(nil), pages...)})
	s.mu.Unlock()
}

// ReadSketch implements core.Vision.
func (s *Stub) ReadSketch(ctx context.Context, pages []core.Page) (core.SketchResult, error) {
	s.record("ReadSketch", pages)
	return s.sketch(ctx)
}

// ReviseSketch mirrors Claude.ReviseSketch; the stub returns the same result.
func (s *Stub) ReviseSketch(ctx context.Context, pages []core.Page, _ core.SketchResult, _ string) (core.SketchResult, error) {
	s.record("ReviseSketch", pages)
	return s.sketch(ctx)
}

// ReviseFromMarkup mirrors Claude.ReviseFromMarkup; the stub returns the same result.
func (s *Stub) ReviseFromMarkup(ctx context.Context, pages []core.Page, _ core.SketchResult, _ string) (core.SketchResult, error) {
	s.record("ReviseFromMarkup", pages)
	return s.sketch(ctx)
}

func (s *Stub) sketch(ctx context.Context) (core.SketchResult, error) {
	if err := ctx.Err(); err != nil {
		return core.SketchResult{}, err
	}
	if s.Err != nil {
		return core.SketchResult{}, s.Err
	}
	if s.Sketch != nil {
		return *s.Sketch, nil
	}
	return CannedSketch(), nil
}

// CannedSketch is the stub's default sketch result: a real, runnable build123d
// script for a 40 x 20 x 10 mm block with a 5 mm through hole that follows the
// same output contract the real prompt asks for.
func CannedSketch() core.SketchResult {
	return core.SketchResult{
		PartName:  "dry_run_block",
		Summary:   "Dry run: a 40 x 20 x 10 mm block with a centred 5 mm through hole.\n\nDimensions (mm):\n- length: 40 (read)\n- width: 20 (read)\n- height: 10 (read)\n- hole diameter: 5 (read)\n- edge fillet: 1 (assumed)\n\nAssumptions:\n- Vertical edges filleted at 1 mm.",
		Build123d: CannedScript,
		Questions: "",
	}
}

// CannedScript is the build123d script CannedSketch returns.
const CannedScript = `# dry_run_block: canned paper-loop stub output
import json
import os
import sys

from build123d import *

PART_NAME = "dry_run_block"
PARAMS = {
    "length": 40.0,  # READ
    "width": 20.0,  # READ
    "height": 10.0,  # READ
    "hole_d": 5.0,  # READ
    "edge_r": 1.0,  # ASSUMED
}
P = PARAMS

part = Box(P["length"], P["width"], P["height"], align=(Align.CENTER, Align.CENTER, Align.MIN))
part = fillet(part.edges().filter_by(Axis.Z), P["edge_r"])
# the cutter runs 1 mm past both faces it opens
part = part - Pos(0, 0, -1) * Cylinder(P["hole_d"] / 2, P["height"] + 2, align=(Align.CENTER, Align.CENTER, Align.MIN))

if not part.is_valid:
    print("part is not a valid solid", file=sys.stderr)
    sys.exit(1)

out = os.environ["OUT_DIR"]
step = os.path.join(out, PART_NAME + ".step")
export_step(part, step)
back = import_step(step)
if len(back.solids()) != len(part.solids()) or abs(back.volume - part.volume) > 0.0005 * part.volume:
    print("STEP round trip changed the part", file=sys.stderr)
    sys.exit(1)
export_stl(part, os.path.join(out, PART_NAME + ".stl"))

visible, hidden = part.project_to_viewport((-100, -100, 70))
size = max(*Compound(children=visible + hidden).bounding_box().size)
svg = ExportSVG(scale=100 / size)
svg.add_layer("Visible")
svg.add_layer("Hidden", line_color=(99, 99, 99), line_type=LineType.ISO_DOT)
svg.add_shape(visible, layer="Visible")
svg.add_shape(hidden, layer="Hidden")
svg.write(os.path.join(out, PART_NAME + ".svg"))

bb = part.bounding_box().size
print(json.dumps({"part": PART_NAME, "volume_mm3": round(part.volume, 3),
                  "bbox_mm": [round(bb.X, 3), round(bb.Y, 3), round(bb.Z, 3)],
                  "solids": len(part.solids())}))
`
