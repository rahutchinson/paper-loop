package backend

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rahutchinson/paper-loop/internal/core"
)

// rmapi document types (model.Document.Type in ddvk/rmapi).
const (
	TypeCollection = "CollectionType"
	TypeDocument   = "DocumentType"
	TypeTemplate   = "TemplateType"
)

// RMAPIConfig configures the rmapi backend.
type RMAPIConfig struct {
	// Bin is the rmapi binary (default "rmapi", looked up on PATH).
	Bin string
	// Host, when set, is exported as RMAPI_HOST so rmapi talks to a
	// self-hosted rmfakecloud instead of the reMarkable cloud (sync B).
	Host string
	// ConfigPath, when set, is exported as RMAPI_CONFIG (rmapi's auth token
	// file; default ~/.rmapi). Use separate files for cloud and rmfakecloud.
	ConfigPath string
	// Env is extra KEY=VALUE pairs passed to rmapi (e.g. RMAPI_TRACE=1).
	Env []string
	// Timeout bounds each rmapi invocation (default 3m).
	Timeout time.Duration
	// Runner executes rmapi; nil means ExecRunner.
	Runner Runner
}

// RMAPI is a core.Backend that shells out to the ddvk/rmapi CLI.
//
// Invocations are serialised: rmapi keeps a local tree cache and each run
// syncs it, so concurrent runs only race each other.
type RMAPI struct {
	cfg RMAPIConfig
	mu  sync.Mutex
}

var _ core.Backend = (*RMAPI)(nil)

// NewRMAPI returns an rmapi backend with defaults filled in.
func NewRMAPI(cfg RMAPIConfig) *RMAPI {
	if cfg.Bin == "" {
		cfg.Bin = "rmapi"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 3 * time.Minute
	}
	if cfg.Runner == nil {
		cfg.Runner = ExecRunner{}
	}
	return &RMAPI{cfg: cfg}
}

// Name implements core.Backend.
func (r *RMAPI) Name() string {
	if r.cfg.Host != "" {
		return "rmapi(" + r.cfg.Host + ")"
	}
	return "rmapi"
}

func (r *RMAPI) env() []string {
	env := append([]string(nil), r.cfg.Env...)
	if r.cfg.Host != "" {
		env = append(env, "RMAPI_HOST="+r.cfg.Host)
	}
	if r.cfg.ConfigPath != "" {
		env = append(env, "RMAPI_CONFIG="+r.cfg.ConfigPath)
	}
	return env
}

// run invokes rmapi non-interactively. "-ni" stops rmapi from prompting for
// a one-time code when it is not authenticated; it fails instead.
func (r *RMAPI) run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	defer cancel()
	full := append([]string{"-ni"}, args...)
	stdout, stderr, err := r.cfg.Runner.Run(ctx, dir, r.env(), r.cfg.Bin, full...)
	if err != nil {
		return stdout, &CmdError{Args: full, Stdout: string(stdout), Stderr: string(stderr), Err: err}
	}
	return stdout, nil
}

// Entry is one node as rmapi's "ls --json" (lower-case keys) or "stat"
// (Go field names) prints it; encoding/json matches keys case-insensitively
// so one struct decodes both.
type Entry struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Type           string   `json:"type"`
	Version        int      `json:"version"`
	ModifiedClient string   `json:"modifiedClient"`
	CurrentPage    int      `json:"currentPage"`
	Starred        bool     `json:"starred"`
	Parent         string   `json:"parent"`
	Tags           []string `json:"tags"`
}

// Modified parses ModifiedClient (RFC 3339, usually with nanoseconds).
func (e Entry) Modified() time.Time {
	t, err := time.Parse(time.RFC3339Nano, e.ModifiedClient)
	if err != nil {
		return time.Time{}
	}
	return t
}

// cleanFolder normalises a tablet folder to "/a/b" form ("/" for root).
func cleanFolder(folder string) string {
	f := path.Clean("/" + strings.TrimSpace(folder))
	return f
}

// dirArg returns folder with a trailing slash. rmapi's NodesByPath treats
// the last path element as a case-insensitive glob (so "/Sketches" would also
// match a document called "sketches", and "[x]" would be a pattern); with a
// trailing slash every element is resolved by exact name and the directory's
// children are listed.
func dirArg(folder string) string {
	f := cleanFolder(folder)
	if f == "/" {
		return "/"
	}
	return f + "/"
}

// isNotFound reports whether rmapi said a path does not exist.
func isNotFound(err error) bool {
	return cmdErrContains(err, "doesnt exist", "doesn't exist", "does not exist", "no matches for")
}

// List implements core.Backend. A folder that does not exist yields no docs
// and no error, so flows can poll folders the user has not created yet.
// Doc.Kind is left empty: rmapi's listing does not say whether a document is
// a notebook or a PDF; use DetectKind on the downloaded archive.
func (r *RMAPI) List(ctx context.Context, folder string) ([]core.Doc, error) {
	folder = cleanFolder(folder)
	out, err := r.run(ctx, "", "-json", "ls", dirArg(folder))
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		if cmdErrContains(err, "flag provided but not defined: -json") {
			return r.listLegacy(ctx, folder)
		}
		return nil, err
	}
	entries, err := ParseLsJSON(out)
	if err != nil {
		return nil, fmt.Errorf("rmapi ls %s: %w", folder, err)
	}
	docs := make([]core.Doc, 0, len(entries))
	for _, e := range entries {
		if e.Type != TypeDocument {
			continue // sub-folders and templates
		}
		docs = append(docs, core.Doc{
			ID:       e.ID,
			Name:     e.Name,
			Folder:   folder,
			Modified: e.Modified(),
		})
	}
	return docs, nil
}

// listLegacy supports rmapi builds without the global -json flag by parsing
// "ls -l". IDs are then paths, and Download fetches by path.
func (r *RMAPI) listLegacy(ctx context.Context, folder string) ([]core.Doc, error) {
	out, err := r.run(ctx, "", "ls", "-l", dirArg(folder))
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var docs []core.Doc
	for _, l := range ParseLsLong(out, time.Local) {
		if l.Dir {
			continue
		}
		docs = append(docs, core.Doc{
			ID:       path.Join(folder, l.Name),
			Name:     l.Name,
			Folder:   folder,
			Modified: l.Modified,
			Coarse:   true, // "ls -l" prints minutes
		})
	}
	return docs, nil
}

// ParseLsJSON extracts the JSON array rmapi prints for "-json ls". Any
// non-JSON noise before the array (warnings, progress) is skipped.
func ParseLsJSON(out []byte) ([]Entry, error) {
	raw, err := extractJSON(out, '[')
	if err != nil {
		return nil, err
	}
	var entries []Entry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("parse ls json: %w", err)
	}
	return entries, nil
}

// ParseStat decodes "rmapi stat" output (a pretty-printed model.Document).
func ParseStat(out []byte) (Entry, error) {
	raw, err := extractJSON(out, '{')
	if err != nil {
		return Entry{}, err
	}
	var e Entry
	if err := json.Unmarshal(raw, &e); err != nil {
		return Entry{}, fmt.Errorf("parse stat json: %w", err)
	}
	return e, nil
}

// extractJSON returns the first JSON value starting with open at the start
// of a line.
func extractJSON(out []byte, open byte) ([]byte, error) {
	for i := 0; i < len(out); i++ {
		if out[i] != open || (i > 0 && out[i-1] != '\n') {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(out[i:]))
		var raw json.RawMessage
		if err := dec.Decode(&raw); err == nil {
			return raw, nil
		}
	}
	if open == '[' && len(bytes.TrimSpace(out)) == 0 {
		return []byte("[]"), nil
	}
	return nil, fmt.Errorf("no JSON %q in rmapi output: %.200q", open, out)
}

// LongEntry is one line of "rmapi ls -l".
type LongEntry struct {
	Name     string
	Dir      bool
	Modified time.Time
}

// rmapi prints t.Local().Format("Jan _2 2006  15:04") + "  " + name [+ "/"].
var lsLongRe = regexp.MustCompile(`^([A-Z][a-z]{2} [ \d]\d \d{4}  \d{2}:\d{2})  (.+)$`)

// ParseLsLong parses "rmapi ls -l" output; times are in loc.
func ParseLsLong(out []byte, loc *time.Location) []LongEntry {
	var res []LongEntry
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		m := lsLongRe.FindStringSubmatch(strings.TrimRight(sc.Text(), "\r"))
		if m == nil {
			continue
		}
		t, err := time.ParseInLocation("Jan _2 2006  15:04", m[1], loc)
		if err != nil {
			continue
		}
		name := m[2]
		dir := strings.HasSuffix(name, "/")
		res = append(res, LongEntry{Name: strings.TrimSuffix(name, "/"), Dir: dir, Modified: t})
	}
	return res
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Download implements core.Backend. rmapi "get" writes "<name>.rmdoc" (a zip
// of the document's blobs: <id>.content, <id>.metadata, <id>/<page>.rm and,
// for PDFs/EPUBs, <id>.pdf / <id>.epub) into its working directory; older
// builds wrote "<name>.zip". The doc is fetched by id when it has one (exact
// even with duplicate names), falling back to its path.
func (r *RMAPI) Download(ctx context.Context, doc core.Doc, destDir string) (string, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(destDir, "rmapi-")
	if err != nil {
		return "", err
	}
	docPath := path.Join(cleanFolder(doc.Folder), doc.Name)
	if uuidRe.MatchString(doc.ID) {
		_, err = r.run(ctx, dir, "get", "--id", doc.ID)
		if err != nil && cmdErrContains(err, "unknown flag") && !strings.Contains(doc.Name, "/") {
			_, err = r.run(ctx, dir, "get", docPath)
		}
	} else {
		_, err = r.run(ctx, dir, "get", docPath)
	}
	if err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	got, err := findArchive(dir)
	if err != nil {
		os.RemoveAll(dir)
		return "", fmt.Errorf("rmapi get %s: %w", docPath, err)
	}
	return got, nil
}

func findArchive(dir string) (string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var found []string
	for _, e := range ents {
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if !e.IsDir() && (ext == ".rmdoc" || ext == ".zip") {
			found = append(found, filepath.Join(dir, e.Name()))
		}
	}
	switch len(found) {
	case 0:
		return "", errors.New("rmapi reported success but wrote no .rmdoc/.zip")
	case 1:
		return found[0], nil
	default:
		return "", fmt.Errorf("rmapi wrote %d archives, expected 1", len(found))
	}
}

// Upload implements core.Backend with "put --force <file> <folder>": the
// visible name is the local file's base name without extension, and an
// existing document of that name is deleted and re-created (its annotations
// are lost). The folder is created if missing. Sketch drawings always get a
// new "rev X" name, so only re-sending the template replaces anything.
func (r *RMAPI) Upload(ctx context.Context, localPath, folder string) error {
	switch strings.ToLower(filepath.Ext(localPath)) {
	case ".pdf", ".epub", ".rmdoc":
	default:
		return fmt.Errorf("rmapi upload %s: only .pdf, .epub and .rmdoc are supported", localPath)
	}
	if _, err := os.Stat(localPath); err != nil {
		return err
	}
	abs, err := filepath.Abs(localPath)
	if err != nil {
		return err
	}
	folder = cleanFolder(folder)
	put := func() error {
		_, err := r.run(ctx, "", "put", "--force", abs, folder)
		return err
	}
	err = put()
	if err != nil && cmdErrContains(err, "directory doesn't exist") {
		if merr := r.MkdirAll(ctx, folder); merr != nil {
			return merr
		}
		err = put()
	}
	return err
}

// MkdirAll creates folder and any missing parents. rmapi's mkdir creates one
// level and prints "entry already exists" (exit 0) when it is there.
func (r *RMAPI) MkdirAll(ctx context.Context, folder string) error {
	folder = cleanFolder(folder)
	if folder == "/" {
		return nil
	}
	cur := ""
	for _, part := range strings.Split(strings.TrimPrefix(folder, "/"), "/") {
		cur += "/" + part
		if _, err := r.run(ctx, "", "mkdir", cur); err != nil && !cmdErrContains(err, "already exists") {
			return err
		}
	}
	return nil
}

// Stat returns rmapi's metadata for the entry at p.
func (r *RMAPI) Stat(ctx context.Context, p string) (Entry, error) {
	out, err := r.run(ctx, "", "stat", cleanFolder(p))
	if err != nil {
		return Entry{}, err
	}
	return ParseStat(out)
}

// Version returns "rmapi version" output (an offline command; useful as a
// health check that the binary exists).
func (r *RMAPI) Version(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	defer cancel()
	out, stderr, err := r.cfg.Runner.Run(ctx, "", r.env(), r.cfg.Bin, "version")
	if err != nil {
		return "", &CmdError{Args: []string{"version"}, Stdout: string(out), Stderr: string(stderr), Err: err}
	}
	return strings.TrimSpace(string(out)), nil
}

// Move moves doc into folder (created if missing), keeping its name. It is
// `rmapi mv <folder>/<name> <dest>`; rmapi moves an entry into dest when
// dest is an existing directory.
func (r *RMAPI) Move(ctx context.Context, doc core.Doc, folder string) error {
	folder = cleanFolder(folder)
	if err := r.MkdirAll(ctx, folder); err != nil {
		return err
	}
	src := path.Join(cleanFolder(doc.Folder), doc.Name)
	if _, err := r.run(ctx, "", "mv", src, folder); err != nil {
		return fmt.Errorf("rmapi mv %s %s: %w", src, folder, err)
	}
	return nil
}
