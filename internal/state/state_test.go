package state

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rahutchinson/paper-loop/internal/core"
)

func TestFilePersistsAcrossOpen(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "state.json")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if s.Seen("a") {
		t.Fatal("fresh state saw a")
	}
	if err := s.Mark("a"); err != nil {
		t.Fatal(err)
	}
	if err := s.Mark("a"); err != nil { // idempotent
		t.Fatal(err)
	}
	if !s.Seen("a") {
		t.Fatal("not seen after mark")
	}
	s2, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if !s2.Seen("a") || s2.Seen("b") {
		t.Errorf("reloaded keys = %v", s2.Keys())
	}
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("perm = %v", fi.Mode().Perm())
	}
	// No temp files left behind (the .lock sidecar is expected).
	ents, _ := os.ReadDir(filepath.Dir(p))
	for _, e := range ents {
		if e.Name() != "state.json" && e.Name() != "state.json.lock" {
			t.Errorf("stray file %s", e.Name())
		}
	}
}

func TestFileCorruptIsError(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	os.WriteFile(p, []byte("{not json"), 0o600)
	if _, err := Open(p); err == nil {
		t.Fatal("want error")
	}
	os.WriteFile(p, []byte("  \n"), 0o600)
	if s, err := Open(p); err != nil || len(s.Keys()) != 0 {
		t.Fatalf("empty file: %v %v", s, err)
	}
}

func TestFileMarkFailureRollsBack(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "state.json")
	s, _ := Open(p)
	// Make the target a directory so rename fails.
	os.Mkdir(p, 0o755)
	if err := s.Mark("x"); err == nil {
		t.Fatal("want error")
	}
	if s.Seen("x") {
		t.Error("failed mark must not be remembered")
	}
}

func TestFileForgetAndPrune(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	s, _ := Open(p)
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.Mark("old")
	now = now.Add(48 * time.Hour)
	s.Mark("new")
	n, err := s.Prune(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC))
	if err != nil || n != 1 {
		t.Fatalf("prune = %d %v", n, err)
	}
	if s.Seen("old") || !s.Seen("new") {
		t.Errorf("keys = %v", s.Keys())
	}
	if err := s.Forget("new"); err != nil {
		t.Fatal(err)
	}
	if err := s.Forget("never"); err != nil {
		t.Fatal(err)
	}
	s2, _ := Open(p)
	if len(s2.Keys()) != 0 {
		t.Errorf("reloaded = %v", s2.Keys())
	}
}

func TestFileConcurrentMarks(t *testing.T) {
	s, _ := Open(filepath.Join(t.TempDir(), "state.json"))
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := s.Mark(Key("k", string(rune('a'+i)))); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	s2, err := Open(s.Path())
	if err != nil || len(s2.Keys()) != 20 {
		t.Fatalf("keys = %d %v", len(s2.Keys()), err)
	}
}

func TestMemory(t *testing.T) {
	var st core.State = NewMemory()
	if st.Seen("x") {
		t.Fatal()
	}
	st.Mark("x")
	if !st.Seen("x") {
		t.Fatal()
	}
}

func TestKeys(t *testing.T) {
	d := core.Doc{ID: "uuid-1", Modified: time.Date(2026, 11, 22, 21, 14, 3, 5, time.FixedZone("x", 3600))}
	k := DocKey("inbox", d)
	if k != "inbox:doc:uuid-1@2026-11-22T20:14:03.000000005Z" {
		t.Errorf("DocKey = %q", k)
	}
	d2 := d
	d2.Modified = d.Modified.Add(time.Nanosecond)
	if DocKey("inbox", d2) == k || DocKey("daily", d) == k {
		t.Error("keys should differ by modified and scope")
	}
	if pk := PageKey("inbox", "uuid-1", "abc123"); pk != "inbox:page:uuid-1:abc123" {
		t.Errorf("PageKey = %q", pk)
	}
	if !strings.HasPrefix(Key("daily", "built", "2026-11-23"), "daily:built:") {
		t.Error("Key")
	}
}

// Two processes (here: two File values) on one state file must not erase
// each other's keys: watch + the morning oneshot share the file.
func TestFileTwoWritersMerge(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	a, _ := Open(p)
	b, _ := Open(p)
	if err := a.Mark("morning:2026-11-23"); err != nil {
		t.Fatal(err)
	}
	if !b.Seen("morning:2026-11-23") {
		t.Fatal("b does not see a's key")
	}
	if err := b.Mark("item:inbox:x"); err != nil {
		t.Fatal(err)
	}
	if err := a.Mark("daily:doc:y"); err != nil {
		t.Fatal(err)
	}
	c, _ := Open(p)
	for _, k := range []string{"morning:2026-11-23", "item:inbox:x", "daily:doc:y"} {
		if !c.Seen(k) {
			t.Errorf("lost key %s: %v", k, c.Keys())
		}
	}
	// A Forget in one is not undone by the other's next write.
	if err := a.Forget("item:inbox:x"); err != nil {
		t.Fatal(err)
	}
	if err := b.Mark("z"); err != nil {
		t.Fatal(err)
	}
	c, _ = Open(p)
	if c.Seen("item:inbox:x") || !c.Seen("z") {
		t.Errorf("keys = %v", c.Keys())
	}
}

func TestFileLockPassExcludes(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	a, _ := Open(p)
	b, _ := Open(p)
	unlock, err := a.LockPass(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := b.LockPass(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second LockPass = %v, want deadline", err)
	}
	// Marks still work while a pass lock is held (separate lock file).
	if err := b.Mark("k"); err != nil {
		t.Fatal(err)
	}
	unlock()
	u2, err := b.LockPass(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	u2()
}
