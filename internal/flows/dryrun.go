package flows

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rahutchinson/paper-loop/internal/core"
)

// DryIntegration stands in for the Integration under --dry-run: events
// are printed to Out instead of sent.
type DryIntegration struct {
	Out io.Writer
	mu  sync.Mutex
	n   int
}

func (h *DryIntegration) Send(_ context.Context, ev core.Event) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.n++
	fmt.Fprintf(h.Out, "[dry-run] event %s title=%q tags=%v files=%v quiet=%v", ev.Type, ev.Title, ev.Tags, ev.Files, ev.Quiet)
	fmt.Fprintln(h.Out)
	if b := strings.TrimSpace(ev.Body); b != "" {
		fmt.Fprintf(h.Out, "          body: %s\n", strings.ReplaceAll(oneLine(b, 600), "\n", "\n                "))
	}
	return fmt.Sprintf("dry-run://event/%d", h.n), nil
}

// DryBackend wraps a Backend for --dry-run: List/Download go to Real,
// Upload copies the file into Dir and prints where it would have gone.
type DryBackend struct {
	Real core.Backend
	Dir  string
	Out  io.Writer
}

func (b *DryBackend) Name() string { return b.Real.Name() + "(dry-run)" }

func (b *DryBackend) List(ctx context.Context, folder string) ([]core.Doc, error) {
	return b.Real.List(ctx, folder)
}

func (b *DryBackend) Download(ctx context.Context, doc core.Doc, dest string) (string, error) {
	return b.Real.Download(ctx, doc, dest)
}

func (b *DryBackend) Upload(_ context.Context, local, folder string) error {
	dst := filepath.Join(b.Dir, strings.TrimPrefix(filepath.Clean("/"+folder), "/"))
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	dst = filepath.Join(dst, filepath.Base(local))
	if err := copyFile(local, dst); err != nil {
		return err
	}
	fmt.Fprintf(b.Out, "[dry-run] upload %q to %s (not sent; copy at %s)\n", filepath.Base(local), folder, dst)
	return nil
}

// Move prints the move a real run would make; nothing on the tablet changes.
func (b *DryBackend) Move(_ context.Context, doc core.Doc, folder string) error {
	fmt.Fprintf(b.Out, "[dry-run] move %q to %s (not moved)\n", doc.Name, folder)
	return nil
}

// OverlayState reads Base but writes only to memory, so a dry run sees what
// was processed before without recording anything.
type OverlayState struct {
	Base core.State
	mu   sync.Mutex
	mem  map[string]bool
}

func (s *OverlayState) Seen(key string) bool {
	s.mu.Lock()
	seen := s.mem[key]
	s.mu.Unlock()
	return seen || (s.Base != nil && s.Base.Seen(key))
}

func (s *OverlayState) Mark(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mem == nil {
		s.mem = map[string]bool{}
	}
	s.mem[key] = true
	return nil
}
