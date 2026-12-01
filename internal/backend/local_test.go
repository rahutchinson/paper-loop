package backend

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/rahutchinson/paper-loop/internal/core"
)

func mustWrite(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func setTime(t *testing.T, p string, tm time.Time) {
	t.Helper()
	if err := os.Chtimes(p, tm, tm); err != nil {
		t.Fatal(err)
	}
}

func byName(docs []core.Doc) map[string]core.Doc {
	m := map[string]core.Doc{}
	for _, d := range docs {
		m[d.Name] = d
	}
	return m
}

func TestLocalList(t *testing.T) {
	root := t.TempDir()
	l, err := NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	inbox := filepath.Join(root, "Inbox")
	old := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 11, 22, 21, 0, 0, 0, time.UTC)

	// Unpacked notebook dir: Modified is the newest file inside.
	nb := filepath.Join(inbox, "Notes")
	mustWrite(t, filepath.Join(nb, "abc.content"), `{"fileType":"notebook"}`)
	mustWrite(t, filepath.Join(nb, "abc", "p1.rm"), "rm")
	setTime(t, filepath.Join(nb, "abc.content"), old)
	setTime(t, filepath.Join(nb, "abc"), old)
	setTime(t, nb, old)
	setTime(t, filepath.Join(nb, "abc", "p1.rm"), newer)

	writeRmdoc(t, filepath.Join(inbox, "Annotated.rmdoc"), "u1", "pdf")
	mustWrite(t, filepath.Join(inbox, "Book.epub"), "epub")
	mustWrite(t, filepath.Join(inbox, "Paper.pdf"), "%PDF")
	mustWrite(t, filepath.Join(inbox, "Photo.JPG"), "jpeg")
	mustWrite(t, filepath.Join(inbox, "readme.txt"), "ignored")
	mustWrite(t, filepath.Join(inbox, ".hidden.pdf"), "ignored")
	mustWrite(t, filepath.Join(inbox, "Subfolder", "Other.pdf"), "not listed here")

	docs, err := l.List(context.Background(), "/Inbox")
	if err != nil {
		t.Fatal(err)
	}
	m := byName(docs)
	if len(docs) != 5 {
		t.Fatalf("docs = %+v", docs)
	}
	if d := m["Notes"]; d.Kind != KindNotebook || d.ID != "Inbox/Notes" || !d.Modified.Equal(newer) || d.Folder != "/Inbox" {
		t.Errorf("Notes = %+v", d)
	}
	if d := m["Annotated"]; d.Kind != KindPDF || d.ID != "Inbox/Annotated.rmdoc" {
		t.Errorf("Annotated = %+v", d)
	}
	if m["Book"].Kind != KindEPUB || m["Paper"].Kind != KindPDF || m["Photo"].Kind != KindImage || m["Photo"].ID != "Inbox/Photo.JPG" {
		t.Errorf("kinds: %+v", m)
	}

	sub, err := l.List(context.Background(), "Inbox/Subfolder")
	if err != nil || len(sub) != 1 || sub[0].Folder != "/Inbox/Subfolder" {
		t.Errorf("sub = %+v %v", sub, err)
	}
	missing, err := l.List(context.Background(), "/Nope")
	if err != nil || missing != nil {
		t.Errorf("missing = %v %v", missing, err)
	}
}

func TestLocalListNoEscape(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	mustWrite(t, filepath.Join(parent, "secret.pdf"), "x")
	l, _ := NewLocal(root)
	docs, err := l.List(context.Background(), "/../")
	if err != nil || len(docs) != 0 {
		t.Errorf("escaped root: %+v %v", docs, err)
	}
	if _, err := l.Download(context.Background(), core.Doc{ID: "../secret.pdf"}, t.TempDir()); err == nil {
		t.Error("download outside root should fail")
	}
}

func TestLocalDownload(t *testing.T) {
	root := t.TempDir()
	l, _ := NewLocal(root)
	mustWrite(t, filepath.Join(root, "Sketches", "Bracket", "id.content"), `{}`)
	mustWrite(t, filepath.Join(root, "Sketches", "Bracket", "id", "p.rm"), "strokes")
	mustWrite(t, filepath.Join(root, "Daily", "Daily 2026-11-23.pdf"), "%PDF")
	ctx := context.Background()
	dest := t.TempDir()

	docs, _ := l.List(ctx, "/Sketches")
	got, err := l.Download(ctx, docs[0], dest)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(got, "id", "p.rm")); err != nil || string(b) != "strokes" {
		t.Errorf("copied page: %q %v", b, err)
	}
	if filepath.Base(got) != "Bracket" {
		t.Errorf("got %q", got)
	}

	docs, _ = l.List(ctx, "/Daily")
	got, err = l.Download(ctx, docs[0], dest)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(got); string(b) != "%PDF" || filepath.Base(got) != "Daily 2026-11-23.pdf" {
		t.Errorf("got %q %q", got, b)
	}
	// Mutating the download leaves the source alone.
	os.WriteFile(got, []byte("changed"), 0o644)
	if b, _ := os.ReadFile(filepath.Join(root, "Daily", "Daily 2026-11-23.pdf")); string(b) != "%PDF" {
		t.Error("download aliased source")
	}
}

func TestLocalUploadReplacesSameName(t *testing.T) {
	root := t.TempDir()
	l, _ := NewLocal(root)
	ctx := context.Background()
	daily := filepath.Join(root, "Daily")
	// An annotated earlier copy as an archive, and an unrelated doc.
	os.MkdirAll(daily, 0o755)
	writeRmdoc(t, filepath.Join(daily, "Daily 2026-11-23.rmdoc"), "u", "pdf")
	mustWrite(t, filepath.Join(daily, "Daily 2026-11-22.pdf"), "yesterday")

	src := filepath.Join(t.TempDir(), "Daily 2026-11-23.pdf")
	mustWrite(t, src, "%PDF new")
	if err := l.Upload(ctx, src, "/Daily"); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(daily)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if len(names) != 2 || names[0] != "Daily 2026-11-22.pdf" || names[1] != "Daily 2026-11-23.pdf" {
		t.Fatalf("names = %v", names)
	}
	if b, _ := os.ReadFile(filepath.Join(daily, "Daily 2026-11-23.pdf")); string(b) != "%PDF new" {
		t.Errorf("content = %q", b)
	}
	// Re-upload over itself works too.
	mustWrite(t, src, "%PDF newer")
	if err := l.Upload(ctx, src, "/Daily"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(daily, "Daily 2026-11-23.pdf")); string(b) != "%PDF newer" {
		t.Errorf("content = %q", b)
	}
}

func TestLocalUploadCreatesFolderAndReplacesNotebookDir(t *testing.T) {
	root := t.TempDir()
	l, _ := NewLocal(root)
	mustWrite(t, filepath.Join(root, "Sketches", "Done", "Widget rev A", "x.content"), "{}")
	src := filepath.Join(t.TempDir(), "Widget rev A.pdf")
	mustWrite(t, src, "%PDF")
	if err := l.Upload(context.Background(), src, "Sketches/Done"); err != nil {
		t.Fatal(err)
	}
	docs, _ := l.List(context.Background(), "/Sketches/Done")
	if len(docs) != 1 || docs[0].Kind != KindPDF {
		t.Errorf("docs = %+v", docs)
	}
	if err := l.Upload(context.Background(), filepath.Join(t.TempDir(), "x.png"), "/Reading"); err == nil {
		t.Error("png upload should fail")
	}
}

func TestDetectKind(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		setup func() string
		want  string
	}{
		{func() string { p := filepath.Join(dir, "a.rmdoc"); writeRmdoc(t, p, "a", "notebook"); return p }, KindNotebook},
		{func() string { p := filepath.Join(dir, "b.zip"); writeRmdoc(t, p, "b", "pdf"); return p }, KindPDF},
		{func() string {
			p := filepath.Join(dir, "c")
			mustWrite(t, filepath.Join(p, "c.content"), `{"fileType":"epub"}`)
			return p
		}, KindEPUB},
		{func() string {
			p := filepath.Join(dir, "d")
			mustWrite(t, filepath.Join(p, "d.content"), `{}`) // no fileType, but has a pdf
			mustWrite(t, filepath.Join(p, "d.pdf"), "%PDF")
			return p
		}, KindPDF},
		{func() string { p := filepath.Join(dir, "e.pdf"); mustWrite(t, p, "%PDF"); return p }, KindPDF},
		{func() string { p := filepath.Join(dir, "f.png"); mustWrite(t, p, "png"); return p }, KindImage},
	}
	for i, c := range cases {
		got, err := DetectKind(c.setup())
		if err != nil || got != c.want {
			t.Errorf("case %d: %q %v want %q", i, got, err, c.want)
		}
	}
	if _, err := DetectKind(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing should error")
	}
}

func TestLocalMove(t *testing.T) {
	l, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "Part rev A.pdf")
	os.WriteFile(src, []byte("%PDF-1.4\n%%EOF\n"), 0o644)
	if err := l.Upload(ctx, src, "/Sketches"); err != nil {
		t.Fatal(err)
	}
	docs, _ := l.List(ctx, "/Sketches")
	if len(docs) != 1 {
		t.Fatalf("docs = %+v", docs)
	}
	if err := l.Move(ctx, docs[0], "/Sketches/Finished/Part"); err != nil {
		t.Fatal(err)
	}
	if docs, _ := l.List(ctx, "/Sketches"); len(docs) != 0 {
		t.Fatalf("still in root: %+v", docs)
	}
	got, _ := l.List(ctx, "/Sketches/Finished/Part")
	if len(got) != 1 || got[0].Name != "Part rev A" {
		t.Fatalf("moved = %+v", got)
	}
	if err := l.Move(ctx, core.Doc{ID: "../x"}, "/A"); err == nil {
		t.Fatal("move outside root allowed")
	}
}

func TestLocalListSkipsPlainSubfolders(t *testing.T) {
	root := t.TempDir()
	l, _ := NewLocal(root)
	// A plain folder that holds a notebook further down is not a doc.
	nb := filepath.Join(root, "Sketches", "Finished", "Part", "Part")
	os.MkdirAll(filepath.Join(nb, "id1"), 0o755)
	os.WriteFile(filepath.Join(nb, "id1.content"), []byte(`{"fileType":"notebook"}`), 0o644)
	os.WriteFile(filepath.Join(nb, "id1", "p.rm"), []byte("x"), 0o644)
	if docs, _ := l.List(context.Background(), "/Sketches"); len(docs) != 0 {
		t.Fatalf("plain subfolder listed as a doc: %+v", docs)
	}
	if docs, _ := l.List(context.Background(), "/Sketches/Finished/Part"); len(docs) != 1 || docs[0].Name != "Part" {
		t.Fatalf("notebook not listed: %+v", docs)
	}
}
