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

const (
	TypeCollection = "CollectionType"
	TypeDocument   = "DocumentType"
	TypeTemplate   = "TemplateType"
)

type RMAPIConfig struct {
	Bin string
	// Host is exported as RMAPI_HOST (rmfakecloud).
	Host string
	// ConfigPath is exported as RMAPI_CONFIG, rmapi's token file.
	ConfigPath string
	Env        []string
	// Default 3m per invocation.
	Timeout time.Duration
	Runner  Runner
}

// RMAPI shells out to ddvk/rmapi. Runs are serialised: concurrent runs race on rmapi's tree cache.
type RMAPI struct {
	cfg RMAPIConfig
	mu  sync.Mutex
}

var _ core.Backend = (*RMAPI)(nil)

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

// -ni makes an unauthenticated rmapi fail instead of prompting for a code.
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

// Entry decodes both "ls --json" (lower-case keys) and "stat" (Go field names): encoding/json matches case-insensitively.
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

func (e Entry) Modified() time.Time {
	t, err := time.Parse(time.RFC3339Nano, e.ModifiedClient)
	if err != nil {
		return time.Time{}
	}
	return t
}

func cleanFolder(folder string) string {
	f := path.Clean("/" + strings.TrimSpace(folder))
	return f
}

// A trailing slash makes rmapi resolve every element by exact name; without it the
// last element is a case-insensitive glob ("/Sketches" would match a doc "sketches").
func dirArg(folder string) string {
	f := cleanFolder(folder)
	if f == "/" {
		return "/"
	}
	return f + "/"
}

func isNotFound(err error) bool {
	return cmdErrContains(err, "doesnt exist", "doesn't exist", "does not exist", "no matches for")
}

// A missing folder yields no docs and no error. Doc.Kind is left empty: the listing
// does not say; use DetectKind on the download.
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

// listLegacy parses "ls -l" for rmapi builds without -json; IDs are then paths.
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

// ParseLsJSON skips any non-JSON noise before the array.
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

type LongEntry struct {
	Name     string
	Dir      bool
	Modified time.Time
}

// rmapi prints t.Local().Format("Jan _2 2006  15:04") + "  " + name [+ "/"].
var lsLongRe = regexp.MustCompile(`^([A-Z][a-z]{2} [ \d]\d \d{4}  \d{2}:\d{2})  (.+)$`)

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

// Download fetches by id when known (exact even with duplicate names), else by path.
// rmapi writes "<name>.rmdoc" (older builds: ".zip") into its working dir.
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

// Upload uses "put --force": an existing doc of the same name is replaced and its
// annotations lost. Only re-sending the template does that; revs get new names.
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

// rmapi mkdir creates one level and exits 0 with "entry already exists".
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

func (r *RMAPI) Stat(ctx context.Context, p string) (Entry, error) {
	out, err := r.run(ctx, "", "stat", cleanFolder(p))
	if err != nil {
		return Entry{}, err
	}
	return ParseStat(out)
}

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

// rmapi mv moves an entry into dest when dest is an existing directory.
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
