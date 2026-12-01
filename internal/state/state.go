// Package state implements core.State as a JSON file, plus helpers that
// build the keys flows use to stay idempotent.
package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rahutchinson/paper-loop/internal/core"
)

// File is a core.State persisted to a JSON file. Every Mark rewrites the file
// atomically (temp file in the same directory, fsync, rename), so a crash
// leaves either the old or the new state, never a torn one.
//
// Several processes may share one file (the long-running `paperloop watch`
// and an ad-hoc `paperloop sync`): every
// write takes an exclusive flock on "<path>.lock", re-reads the file and
// applies just its own change before writing, so no process erases keys
// another one added. Seen re-reads the file when it changed on disk. For
// whole passes, LockPass serialises processes on "<path>.pass.lock".
type File struct {
	path string
	now  func() time.Time

	mu   sync.Mutex
	keys map[string]time.Time
	// stamp of the file content currently in keys (size + mtime), so Seen
	// only re-reads after another process wrote.
	stamp fileStamp
}

type fileStamp struct {
	size  int64
	mtime time.Time
	ok    bool
}

var _ core.State = (*File)(nil)

type fileFormat struct {
	Version int                  `json:"version"`
	Keys    map[string]time.Time `json:"keys"`
}

// Open loads path, or starts empty if it does not exist. A corrupt file is an
// error rather than silently forgotten state (which would re-post everything).
func Open(path string) (*File, error) {
	f := &File{path: path, now: time.Now, keys: map[string]time.Time{}}
	keys, st, err := readKeys(path)
	if err != nil {
		return nil, err
	}
	f.keys, f.stamp = keys, st
	return f, nil
}

// readKeys loads the keys in path (empty when missing or blank).
func readKeys(path string) (map[string]time.Time, fileStamp, error) {
	keys := map[string]time.Time{}
	fh, err := os.Open(path)
	if os.IsNotExist(err) {
		return keys, fileStamp{ok: true}, nil
	}
	if err != nil {
		return nil, fileStamp{}, err
	}
	defer fh.Close()
	info, err := fh.Stat()
	if err != nil {
		return nil, fileStamp{}, err
	}
	b, err := io.ReadAll(fh)
	if err != nil {
		return nil, fileStamp{}, err
	}
	st := fileStamp{size: info.Size(), mtime: info.ModTime(), ok: true}
	if len(strings.TrimSpace(string(b))) == 0 {
		return keys, st, nil
	}
	var ff fileFormat
	if err := json.Unmarshal(b, &ff); err != nil {
		return nil, fileStamp{}, fmt.Errorf("state %s: %w", path, err)
	}
	for k, v := range ff.Keys {
		keys[k] = v
	}
	return keys, st, nil
}

func statStamp(path string) fileStamp {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return fileStamp{ok: true}
	}
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{size: info.Size(), mtime: info.ModTime(), ok: true}
}

// refresh re-reads the file if another process changed it. Errors keep the
// in-memory view (the next write reports them). Caller holds f.mu.
func (f *File) refresh() {
	st := statStamp(f.path)
	if st.ok && f.stamp.ok && st == f.stamp {
		return
	}
	if keys, nst, err := readKeys(f.path); err == nil {
		f.keys, f.stamp = keys, nst
	}
}

// Path is the backing file.
func (f *File) Path() string { return f.path }

// Seen implements core.State.
func (f *File) Seen(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refresh()
	_, ok := f.keys[key]
	return ok
}

// update runs change on the current on-disk keys under the inter-process
// lock and writes the result if change reports a modification.
func (f *File) update(change func(keys map[string]time.Time) bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	unlock, err := flockPath(context.Background(), f.path+".lock")
	if err != nil {
		return err
	}
	defer unlock()
	keys, st, err := readKeys(f.path)
	if err != nil {
		return err
	}
	f.keys, f.stamp = keys, st
	work := make(map[string]time.Time, len(keys)+1)
	for k, v := range keys {
		work[k] = v
	}
	if !change(work) {
		return nil
	}
	if err := f.save(work); err != nil {
		return err
	}
	f.keys, f.stamp = work, statStamp(f.path)
	return nil
}

// Mark implements core.State. Marking an already-seen key is a no-op.
func (f *File) Mark(key string) error {
	return f.update(func(keys map[string]time.Time) bool {
		if _, ok := keys[key]; ok {
			return false
		}
		keys[key] = f.now().UTC()
		return true
	})
}

// Forget removes a key (e.g. to force reprocessing). Unknown keys are a no-op.
func (f *File) Forget(key string) error {
	return f.update(func(keys map[string]time.Time) bool {
		if _, ok := keys[key]; !ok {
			return false
		}
		delete(keys, key)
		return true
	})
}

// Prune drops keys marked before cutoff and returns how many were removed.
func (f *File) Prune(cutoff time.Time) (int, error) {
	n := 0
	err := f.update(func(keys map[string]time.Time) bool {
		for k, t := range keys {
			if t.Before(cutoff) {
				delete(keys, k)
				n++
			}
		}
		return n > 0
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// Keys returns all keys, sorted.
func (f *File) Keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refresh()
	out := make([]string, 0, len(f.keys))
	for k := range f.keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// LockPass takes the inter-process pass lock ("<path>.pass.lock"), waiting
// until it is free or ctx ends, and returns its release func. Flows hold it
// for a whole pass so two paperloop processes never process the same
// document (or run rmapi) at the same time.
func (f *File) LockPass(ctx context.Context) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
		return nil, err
	}
	unlock, err := flockPath(ctx, f.path+".pass.lock")
	if err != nil {
		return nil, fmt.Errorf("state: pass lock: %w", err)
	}
	return unlock, nil
}

// flockPath takes an exclusive flock on path (created if missing), polling
// until it is free or ctx ends.
func flockPath(ctx context.Context, path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	fh, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(fh.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			fh.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			fh.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return func() {
		syscall.Flock(int(fh.Fd()), syscall.LOCK_UN)
		fh.Close()
	}, nil
}

func (f *File) save(keys map[string]time.Time) error {
	b, err := json.MarshalIndent(fileFormat{Version: 1, Keys: keys}, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(f.path, append(b, '\n'), 0o600)
}

// WriteFileAtomic writes data to path via a temp file in the same directory
// and a rename, creating the directory if needed.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(name)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	ok = true
	if d, err := os.Open(dir); err == nil { // persist the rename
		d.Sync()
		d.Close()
	}
	return nil
}

// Memory is an in-memory core.State for tests and --dry-run.
type Memory struct {
	mu   sync.Mutex
	keys map[string]bool
}

var _ core.State = (*Memory)(nil)

// NewMemory returns an empty in-memory state.
func NewMemory() *Memory { return &Memory{keys: map[string]bool{}} }

// Seen implements core.State.
func (m *Memory) Seen(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.keys[key]
}

// Mark implements core.State.
func (m *Memory) Mark(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keys[key] = true
	return nil
}

// DocKey identifies one version of a document: "<scope>:doc:<id>@<modified>".
// scope is the flow name ("sketch", "sketch-markup") so flows sharing a
// doc do not shadow each other. Modified is rendered in UTC with nanoseconds
// so any change on the tablet yields a new key.
func DocKey(scope string, d core.Doc) string {
	return scope + ":doc:" + d.ID + "@" + d.Modified.UTC().Format(time.RFC3339Nano)
}

// PageKey identifies one page's content: "<scope>:page:<docID>:<hash>". Use
// core.Page.Hash (hash of the source .rm) so unchanged pages are skipped even
// when the document as a whole was modified.
func PageKey(scope, docID, hash string) string {
	return scope + ":page:" + docID + ":" + hash
}

// Key joins arbitrary parts with ":" for flow-specific keys
// (e.g. Key("sketch", "final", docID)).
func Key(parts ...string) string { return strings.Join(parts, ":") }
