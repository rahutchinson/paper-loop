package backend

import (
	"archive/zip"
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

// call is one recorded rmapi invocation.
type call struct {
	Dir  string
	Env  []string
	Name string
	Args []string
}

func (c call) argLine() string { return strings.Join(c.Args, " ") }

// fakeRunner answers rmapi invocations from a handler keyed on the argument
// line. Outputs mirror what ddvk/rmapi prints (see testdata/).
type fakeRunner struct {
	mu      sync.Mutex
	calls   []call
	handler func(c call) (stdout, stderr string, err error)
}

func (f *fakeRunner) Run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
	c := call{Dir: dir, Env: env, Name: name, Args: args}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	out, errOut, err := f.handler(c)
	return []byte(out), []byte(errOut), err
}

var errExit1 = errors.New("exit status 1")

// rmapiErr is how rmapi reports a failed command: log.Error to stderr, exit 1.
func rmapiErr(msg string) (string, string, error) {
	return "", "ERROR: 2026/11/23 10:00:00 main.go:93: Error:  " + msg + "\n", errExit1
}

func readTestdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRMAPIListParsesJSONAndFiltersFolders(t *testing.T) {
	ls := readTestdata(t, "ls_inbox.json.txt")
	fr := &fakeRunner{handler: func(c call) (string, string, error) {
		if c.argLine() == "-ni -json ls /Inbox/" {
			return "some warning line\n" + ls, "", nil
		}
		return rmapiErr("unexpected " + c.argLine())
	}}
	r := NewRMAPI(RMAPIConfig{Bin: "/opt/rmapi", Host: "http://rmfake:3000", ConfigPath: "/cfg/rmfake", Runner: fr})
	docs, err := r.List(context.Background(), "Inbox")
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 2 {
		t.Fatalf("got %d docs, want 2: %+v", len(docs), docs)
	}
	d := docs[0]
	if d.ID != "5b4f2a1e-9c3d-4e2f-8a6b-1c2d3e4f5a6b" || d.Name != "Inbox Notes" || d.Folder != "/Inbox" {
		t.Errorf("doc = %+v", d)
	}
	want := time.Date(2026, 11, 22, 21, 14, 3, 123456000, time.UTC)
	if !d.Modified.Equal(want) {
		t.Errorf("modified = %v want %v", d.Modified, want)
	}
	if docs[1].Name != "Groceries [draft]" {
		t.Errorf("second doc = %+v", docs[1])
	}
	c := fr.calls[0]
	if c.Name != "/opt/rmapi" {
		t.Errorf("bin = %q", c.Name)
	}
	env := strings.Join(c.Env, "\n")
	if !strings.Contains(env, "RMAPI_HOST=http://rmfake:3000") || !strings.Contains(env, "RMAPI_CONFIG=/cfg/rmfake") {
		t.Errorf("env = %v", c.Env)
	}
	if r.Name() != "rmapi(http://rmfake:3000)" {
		t.Errorf("name = %q", r.Name())
	}
}

// The morning paper is uploaded with modifiedClient at exactly 12:00:00Z.
// That is a precise time, not a coarse one: treating it as coarse had every
// Daily re-downloaded every pass until the cloud returned 401s and stalled.
func TestRMAPIListWholeMinuteJSONTimeIsNotCoarse(t *testing.T) {
	ls := `[{"id":"968c8176-bf34-4c47-b065-2f9acbdc1a7a","name":"Daily 2026-11-28","type":"DocumentType","modifiedClient":"2026-11-28T12:00:00Z"}]`
	fr := &fakeRunner{handler: func(c call) (string, string, error) { return ls, "", nil }}
	docs, err := NewRMAPI(RMAPIConfig{Bin: "rmapi", Runner: fr}).List(context.Background(), "/Daily")
	if err != nil || len(docs) != 1 {
		t.Fatalf("docs = %+v, err = %v", docs, err)
	}
	if docs[0].Coarse {
		t.Errorf("JSON listing marked coarse: %+v", docs[0])
	}
}

func TestRMAPINoEnvWhenUnset(t *testing.T) {
	fr := &fakeRunner{handler: func(c call) (string, string, error) { return "[]\n", "", nil }}
	r := NewRMAPI(RMAPIConfig{Runner: fr})
	docs, err := r.List(context.Background(), "/")
	if err != nil || len(docs) != 0 {
		t.Fatalf("docs=%v err=%v", docs, err)
	}
	c := fr.calls[0]
	if c.Name != "rmapi" || len(c.Env) != 0 || c.argLine() != "-ni -json ls /" {
		t.Errorf("call = %+v", c)
	}
	if r.Name() != "rmapi" {
		t.Errorf("name = %q", r.Name())
	}
}

func TestRMAPIListMissingFolderIsEmpty(t *testing.T) {
	fr := &fakeRunner{handler: func(c call) (string, string, error) {
		return rmapiErr("entry 'Sketches' doesnt exist")
	}}
	docs, err := NewRMAPI(RMAPIConfig{Runner: fr}).List(context.Background(), "/Sketches")
	if err != nil || docs != nil {
		t.Fatalf("docs=%v err=%v", docs, err)
	}
}

func TestRMAPIListOtherErrorPropagates(t *testing.T) {
	fr := &fakeRunner{handler: func(c call) (string, string, error) {
		return "", "ERROR: failed to build documents tree, last error: unauthorized\n", errExit1
	}}
	_, err := NewRMAPI(RMAPIConfig{Runner: fr}).List(context.Background(), "/Inbox")
	var ce *CmdError
	if !errors.As(err, &ce) || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("err = %v", err)
	}
}

func TestRMAPIListLegacyFallback(t *testing.T) {
	long := readTestdata(t, "ls_long.txt")
	fr := &fakeRunner{handler: func(c call) (string, string, error) {
		switch c.argLine() {
		case "-ni -json ls /Daily/":
			return "", "flag provided but not defined: -json\nUsage of rmapi:\n", errors.New("exit status 2")
		case "-ni ls -l /Daily/":
			return long, "", nil
		}
		return rmapiErr("unexpected")
	}}
	docs, err := NewRMAPI(RMAPIConfig{Runner: fr}).List(context.Background(), "/Daily")
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 2 || docs[0].ID != "/Daily/Inbox Notes" || docs[1].Name != "Daily 2026-11-03" {
		t.Fatalf("docs = %+v", docs)
	}
	if docs[0].Modified.Year() != 2026 || docs[0].Modified.Hour() != 21 {
		t.Errorf("modified = %v", docs[0].Modified)
	}
}

func TestParseLsJSONEdgeCases(t *testing.T) {
	if e, err := ParseLsJSON([]byte("")); err != nil || len(e) != 0 {
		t.Errorf("empty: %v %v", e, err)
	}
	if e, err := ParseLsJSON([]byte("[]\n")); err != nil || len(e) != 0 {
		t.Errorf("[]: %v %v", e, err)
	}
	if _, err := ParseLsJSON([]byte("[f]\tfoo\n[d]\tbar\n")); err == nil {
		t.Error("plain ls output should not parse as JSON")
	}
	// "[" inside a name on a noise line must not confuse extraction.
	e, err := ParseLsJSON([]byte("note: x[1]\n[{\"id\":\"a\",\"name\":\"n\",\"type\":\"DocumentType\"}]\n"))
	if err != nil || len(e) != 1 || e[0].ID != "a" {
		t.Errorf("noise: %v %v", e, err)
	}
}

func TestParseStat(t *testing.T) {
	e, err := ParseStat([]byte(readTestdata(t, "stat_doc.txt")))
	if err != nil {
		t.Fatal(err)
	}
	if e.ID != "5b4f2a1e-9c3d-4e2f-8a6b-1c2d3e4f5a6b" || e.Type != TypeDocument || e.Version != 12 || e.Modified().IsZero() {
		t.Errorf("entry = %+v", e)
	}
}

func TestRMAPIStat(t *testing.T) {
	st := readTestdata(t, "stat_doc.txt")
	fr := &fakeRunner{handler: func(c call) (string, string, error) {
		if c.argLine() == "-ni stat /Inbox/Inbox Notes" {
			return st, "", nil
		}
		return rmapiErr("file doesn't exist")
	}}
	e, err := NewRMAPI(RMAPIConfig{Runner: fr}).Stat(context.Background(), "Inbox/Inbox Notes")
	if err != nil || e.Name != "Inbox Notes" {
		t.Fatalf("e=%+v err=%v", e, err)
	}
}

// writeRmdoc creates a minimal .rmdoc like rmapi's FetchDocument does.
func writeRmdoc(t *testing.T, p, id, fileType string) {
	t.Helper()
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	files := map[string]string{
		id + ".content":         `{"fileType":"` + fileType + `","pageCount":1}`,
		id + ".metadata":        `{"visibleName":"x","type":"DocumentType"}`,
		id + "/page-1-uuid.rm":  "reMarkable .lines file, version=6          ",
		id + "/page-1-uuid.txt": "",
	}
	if fileType == "pdf" {
		files[id+".pdf"] = "%PDF-1.4\n"
	}
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func TestRMAPIDownloadByID(t *testing.T) {
	id := "5b4f2a1e-9c3d-4e2f-8a6b-1c2d3e4f5a6b"
	fr := &fakeRunner{}
	fr.handler = func(c call) (string, string, error) {
		if c.argLine() != "-ni get --id "+id {
			return rmapiErr("unexpected " + c.argLine())
		}
		if c.Dir == "" {
			t.Error("get must run in the download dir")
		}
		writeRmdoc(t, filepath.Join(c.Dir, "Inbox Notes.rmdoc"), id, "notebook")
		return "downloading: [Inbox Notes]...\nOK\n", "", nil
	}
	dest := t.TempDir()
	r := NewRMAPI(RMAPIConfig{Runner: fr})
	got, err := r.Download(context.Background(), core.Doc{ID: id, Name: "Inbox Notes", Folder: "/Inbox"}, dest)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(got) != "Inbox Notes.rmdoc" || filepath.Dir(filepath.Dir(got)) != dest {
		t.Errorf("got %q", got)
	}
	if k, err := DetectKind(got); err != nil || k != KindNotebook {
		t.Errorf("kind %q %v", k, err)
	}
	// A second download lands in a fresh directory.
	got2, err := r.Download(context.Background(), core.Doc{ID: id, Name: "Inbox Notes", Folder: "/Inbox"}, dest)
	if err != nil || filepath.Dir(got2) == filepath.Dir(got) {
		t.Errorf("second download %q %v", got2, err)
	}
}

func TestRMAPIDownloadFallsBackToPathOnOldBinary(t *testing.T) {
	id := "5b4f2a1e-9c3d-4e2f-8a6b-1c2d3e4f5a6b"
	fr := &fakeRunner{}
	fr.handler = func(c call) (string, string, error) {
		switch c.argLine() {
		case "-ni get --id " + id:
			return rmapiErr("unknown flag: --id")
		case "-ni get /Daily/Daily 2026-11-23":
			writeRmdoc(t, filepath.Join(c.Dir, "Daily 2026-11-23.zip"), id, "pdf")
			return "OK\n", "", nil
		}
		return rmapiErr("unexpected " + c.argLine())
	}
	got, err := NewRMAPI(RMAPIConfig{Runner: fr}).Download(context.Background(),
		core.Doc{ID: id, Name: "Daily 2026-11-23", Folder: "/Daily"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if k, _ := DetectKind(got); k != KindPDF {
		t.Errorf("kind = %q", k)
	}
}

func TestRMAPIDownloadByPathForNonUUID(t *testing.T) {
	fr := &fakeRunner{}
	fr.handler = func(c call) (string, string, error) {
		if c.argLine() == "-ni get /Inbox/Notes" {
			writeRmdoc(t, filepath.Join(c.Dir, "Notes.rmdoc"), "x", "notebook")
			return "OK\n", "", nil
		}
		return rmapiErr("unexpected " + c.argLine())
	}
	if _, err := NewRMAPI(RMAPIConfig{Runner: fr}).Download(context.Background(),
		core.Doc{ID: "/Inbox/Notes", Name: "Notes", Folder: "/Inbox"}, t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func TestRMAPIDownloadNoArchiveIsError(t *testing.T) {
	fr := &fakeRunner{handler: func(c call) (string, string, error) { return "OK\n", "", nil }}
	dest := t.TempDir()
	_, err := NewRMAPI(RMAPIConfig{Runner: fr}).Download(context.Background(),
		core.Doc{ID: "/Inbox/Notes", Name: "Notes", Folder: "/Inbox"}, dest)
	if err == nil {
		t.Fatal("want error")
	}
	if ents, _ := os.ReadDir(dest); len(ents) != 0 {
		t.Errorf("temp dir not cleaned: %v", ents)
	}
}

func TestRMAPIUploadCreatesFolderAndRetries(t *testing.T) {
	pdf := filepath.Join(t.TempDir(), "Widget rev A.pdf")
	os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o644)
	folderMade := map[string]bool{}
	fr := &fakeRunner{}
	fr.handler = func(c call) (string, string, error) {
		a := c.Args
		switch {
		case len(a) == 5 && a[1] == "put" && a[2] == "--force" && a[3] == pdf && a[4] == "/Sketches/Done":
			if !folderMade["/Sketches/Done"] {
				return rmapiErr("directory doesn't exist")
			}
			return "uploading: [" + pdf + "]...OK\n", "", nil
		case len(a) == 3 && a[1] == "mkdir":
			if a[2] == "/Sketches" {
				return "entry already exists\n", "", nil
			}
			folderMade[a[2]] = true
			return "", "", nil
		}
		return rmapiErr("unexpected " + c.argLine())
	}
	if err := NewRMAPI(RMAPIConfig{Runner: fr}).Upload(context.Background(), pdf, "/Sketches/Done/"); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, c := range fr.calls {
		lines = append(lines, c.Args[1]+" "+c.Args[len(c.Args)-1])
	}
	want := "put /Sketches/Done|mkdir /Sketches|mkdir /Sketches/Done|put /Sketches/Done"
	if got := strings.Join(lines, "|"); got != want {
		t.Errorf("calls = %s\nwant    %s", got, want)
	}
}

func TestRMAPIUploadRejectsUnsupported(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.png")
	os.WriteFile(p, []byte("x"), 0o644)
	fr := &fakeRunner{handler: func(c call) (string, string, error) { return "", "", nil }}
	if err := NewRMAPI(RMAPIConfig{Runner: fr}).Upload(context.Background(), p, "/Reading"); err == nil {
		t.Fatal("want error")
	}
	if len(fr.calls) != 0 {
		t.Error("rmapi should not run")
	}
}

func TestRMAPIUploadOtherErrorNotRetried(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.pdf")
	os.WriteFile(p, []byte("%PDF"), 0o644)
	fr := &fakeRunner{handler: func(c call) (string, string, error) { return rmapiErr("failed to upload file") }}
	if err := NewRMAPI(RMAPIConfig{Runner: fr}).Upload(context.Background(), p, "/Reading"); err == nil {
		t.Fatal("want error")
	}
	if len(fr.calls) != 1 {
		t.Errorf("calls = %d", len(fr.calls))
	}
}

func TestRMAPITimeout(t *testing.T) {
	r := NewRMAPI(RMAPIConfig{Timeout: 20 * time.Millisecond, Runner: runnerFunc(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})})
	_, err := r.List(context.Background(), "/Inbox")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}

type runnerFunc func(ctx context.Context) error

func (f runnerFunc) Run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
	return nil, nil, f(ctx)
}

func TestRMAPIVersion(t *testing.T) {
	fr := &fakeRunner{handler: func(c call) (string, string, error) {
		if c.argLine() == "version" {
			return "v0.0.35\n", "", nil
		}
		return rmapiErr("x")
	}}
	v, err := NewRMAPI(RMAPIConfig{Runner: fr}).Version(context.Background())
	if err != nil || v != "v0.0.35" {
		t.Fatalf("v=%q err=%v", v, err)
	}
}

func TestDirArg(t *testing.T) {
	for in, want := range map[string]string{"": "/", "/": "/", "Inbox": "/Inbox/", "/Inbox/": "/Inbox/", "/a/../b": "/b/", "/../..": "/"} {
		if got := dirArg(in); got != want {
			t.Errorf("dirArg(%q) = %q want %q", in, got, want)
		}
	}
}

// TestExecRunner runs a real process (sh) to cover the os/exec layer.
func TestExecRunner(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	dir := t.TempDir()
	out, errOut, err := ExecRunner{}.Run(context.Background(), dir, []string{"PL_TEST=hi"}, "/bin/sh", "-c", `printf "%s %s" "$PL_TEST" "$(pwd)"; echo oops >&2`)
	if err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(dir)
	if string(out) != "hi "+real && string(out) != "hi "+dir {
		t.Errorf("out = %q", out)
	}
	if strings.TrimSpace(string(errOut)) != "oops" {
		t.Errorf("stderr = %q", errOut)
	}
	_, _, err = ExecRunner{}.Run(context.Background(), "", nil, "/bin/sh", "-c", "exit 1")
	if err == nil {
		t.Error("want exit error")
	}
}

func TestRMAPIMoveMakesFoldersThenMoves(t *testing.T) {
	fr := &fakeRunner{handler: func(c call) (string, string, error) {
		if strings.HasPrefix(c.argLine(), "-ni mkdir /Sketches") && !strings.Contains(c.argLine(), "Finished") {
			return rmapiErr("entry already exists")
		}
		return "", "", nil
	}}
	r := NewRMAPI(RMAPIConfig{Runner: fr})
	doc := core.Doc{ID: "u1", Name: "Scale holder rev C", Folder: "/Sketches"}
	if err := r.Move(context.Background(), doc, "/Sketches/Finished/Scale holder"); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range fr.calls {
		got = append(got, c.argLine())
	}
	want := []string{
		"-ni mkdir /Sketches",
		"-ni mkdir /Sketches/Finished",
		"-ni mkdir /Sketches/Finished/Scale holder",
		"-ni mv /Sketches/Scale holder rev C /Sketches/Finished/Scale holder",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
