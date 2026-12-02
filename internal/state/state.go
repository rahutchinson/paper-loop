// Package state is the JSON file that keeps passes idempotent.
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

// File is written atomically (temp, fsync, rename). Processes may share it: each write
// takes a flock on <path>.lock, re-reads and applies only its own change, so none
// erases another's keys. LockPass serialises whole passes on <path>.pass.lock.
type File struct {
	path string
	now  func() time.Time

	mu   sync.Mutex
	keys map[string]time.Time
	// size+mtime of the content in keys, so Seen re-reads only after another write.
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

// A corrupt file is an error: silently forgetting state would re-post everything.
func Open(path string) (*File, error) {
	f := &File{path: path, now: time.Now, keys: map[string]time.Time{}}
	keys, st, err := readKeys(path)
	if err != nil {
		return nil, err
	}
	f.keys, f.stamp = keys, st
	return f, nil
}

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

// Errors keep the in-memory view; the next write reports them. Caller holds f.mu.
func (f *File) refresh() {
	st := statStamp(f.path)
	if st.ok && f.stamp.ok && st == f.stamp {
		return
	}
	if keys, nst, err := readKeys(f.path); err == nil {
		f.keys, f.stamp = keys, nst
	}
}

func (f *File) Path() string { return f.path }

func (f *File) Seen(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refresh()
	_, ok := f.keys[key]
	return ok
}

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

func (f *File) Mark(key string) error {
	return f.update(func(keys map[string]time.Time) bool {
		if _, ok := keys[key]; ok {
			return false
		}
		keys[key] = f.now().UTC()
		return true
	})
}

func (f *File) Forget(key string) error {
	return f.update(func(keys map[string]time.Time) bool {
		if _, ok := keys[key]; !ok {
			return false
		}
		delete(keys, key)
		return true
	})
}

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

// LockPass is held for a whole pass so two processes never handle the same doc
// (or run rmapi) at once.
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

type Memory struct {
	mu   sync.Mutex
	keys map[string]bool
}

var _ core.State = (*Memory)(nil)

func NewMemory() *Memory { return &Memory{keys: map[string]bool{}} }

func (m *Memory) Seen(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.keys[key]
}

func (m *Memory) Mark(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keys[key] = true
	return nil
}

// DocKey is "<scope>:doc:<id>@<modified>", modified in UTC with nanoseconds.
func DocKey(scope string, d core.Doc) string {
	return scope + ":doc:" + d.ID + "@" + d.Modified.UTC().Format(time.RFC3339Nano)
}

// PageKey uses the page's content hash, so unchanged pages are skipped when the doc changes.
func PageKey(scope, docID, hash string) string {
	return scope + ":page:" + docID + ":" + hash
}

func Key(parts ...string) string { return strings.Join(parts, ":") }
