package main

import (
	"bufio"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	paperloop "github.com/rahutchinson/paper-loop"
	"github.com/rahutchinson/paper-loop/internal/catalog"
	"github.com/rahutchinson/paper-loop/internal/config"
	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/pdf"
)

//go:embed site
var siteFiles embed.FS

// site is the settings and status website served by `paperloop watch`.
//
//	GET  /                         the page (site/index.html)
//	GET  /api/status               sync state and setup checks
//	GET  /api/settings             every key: file value, effective value, default, env, help
//	PUT  /api/settings             {"values": {"section.key": value}}: validate, save, reload
//	POST /api/run/{sync,template}
//	GET  /api/docs                 the doc catalog
//	POST /api/docs/{resync,ignore,unignore}  {"name": "..."}
//	GET  /api/logs                 recent log lines
//	GET  /api/events               recent events from the events log (no integration)
//
// There is no login. Requests that change something must carry
// "X-Paperloop: 1" (a browser on another site cannot send it without a
// CORS preflight, which is never granted) and, when the browser sends an
// Origin, come from this host.
type site struct {
	g    globals
	logs *ring

	mu       sync.Mutex
	cfg      config.Config
	w        *watcher
	buildErr error
	cancel   context.CancelFunc
	started  time.Time
}

func newSite(cfg config.Config, g globals, logs *ring) *site {
	return &site{cfg: cfg, g: g, logs: logs, started: time.Now()}
}

func (s *site) config() config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

func (s *site) setCancel(c context.CancelFunc) {
	s.mu.Lock()
	s.cancel = c
	s.mu.Unlock()
}

func (s *site) setBuild(w *watcher, err error) {
	s.mu.Lock()
	s.w, s.buildErr = w, err
	s.mu.Unlock()
}

func (s *site) current() (*watcher, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w, s.buildErr
}

// configPath is where settings are saved.
func (s *site) configPath() string {
	if p := s.config().Path; p != "" {
		return p
	}
	return config.DefaultPath()
}

// reloadConfig re-reads the config from disk.
func (s *site) reloadConfig() error {
	path := s.config().Path
	if path == "" {
		if _, err := os.Stat(config.DefaultPath()); err == nil {
			path = config.DefaultPath()
		}
	}
	c, err := config.Load(path)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg = c
	s.mu.Unlock()
	return nil
}

// restart stops the running loop; cmdWatch reloads and rebuilds.
func (s *site) restart() {
	s.mu.Lock()
	c := s.cancel
	s.mu.Unlock()
	if c != nil {
		c()
	}
}

func (s *site) handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(siteFiles, "site")
	mux.Handle("/", http.FileServerFS(static))
	watch := func(rw http.ResponseWriter, r *http.Request) {
		w, err := s.current()
		if w == nil {
			msg := "not running"
			if err != nil {
				msg = err.Error()
			}
			if r.URL.Path == "/healthz" {
				writeJSON(rw, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": msg})
				return
			}
			http.Error(rw, msg, http.StatusServiceUnavailable)
			return
		}
		w.handler().ServeHTTP(rw, r)
	}
	mux.HandleFunc("/hook", watch)
	mux.HandleFunc("/hook/sync", watch)
	mux.HandleFunc("/healthz", watch)

	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("GET /api/settings", s.getSettings)
	mux.HandleFunc("PUT /api/settings", s.guard(s.putSettings))
	mux.HandleFunc("POST /api/run/{what}", s.guard(s.run))
	mux.HandleFunc("GET /api/docs", s.docs)
	mux.HandleFunc("POST /api/docs/{op}", s.guard(s.docOp))
	mux.HandleFunc("GET /api/logs", func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, 200, map[string]any{"lines": s.logs.lines()})
	})
	mux.HandleFunc("GET /api/events", s.events)
	return s.hostCheck(mux)
}

// hostCheck refuses requests whose Host is a name the site was not told to
// answer to. A DNS-rebinding page reaches a localhost server under its own
// domain name, same-origin as far as the browser can tell; the Host header
// is the one thing it cannot fake. IP literals cannot be rebound and
// localhost resolves locally, so both are always allowed. The webhook and
// health endpoints are exempt: they return nothing private and are called
// by other containers under whatever name the network gives this one.
func (s *site) hostCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/healthz" || p == "/hook" || p == "/hook/sync" || hostAllowed(r.Host, s.config().Server.AllowedHosts) {
			next.ServeHTTP(rw, r)
			return
		}
		http.Error(rw, fmt.Sprintf("paperloop: host %q is not allowed. Open the site by IP address or as localhost, or add this name to server.allowed_hosts in paperloop.toml (env PAPERLOOP_SERVER_ALLOWED_HOSTS).", r.Host), http.StatusForbidden)
	})
}

// hostAllowed reports whether a Host header value (host or host:port) is
// localhost, an IP address, or one of the whitespace-separated extra names.
func hostAllowed(hostport, extra string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if host == "localhost" || net.ParseIP(host) != nil {
		return true
	}
	for _, a := range strings.Fields(strings.ToLower(extra)) {
		if host == strings.TrimSuffix(a, ".") {
			return true
		}
	}
	return false
}

// guard rejects cross-site and read-only writes.
func (s *site) guard(h http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Paperloop") != "1" {
			writeErr(rw, http.StatusForbidden, errors.New("missing X-Paperloop header"))
			return
		}
		if o := r.Header.Get("Origin"); o != "" {
			u, err := url.Parse(o)
			if err != nil || u.Host != r.Host {
				writeErr(rw, http.StatusForbidden, errors.New("cross-origin request refused"))
				return
			}
		}
		if s.config().Server.ReadOnly {
			writeErr(rw, http.StatusForbidden, errors.New("the settings site is read-only (server.read_only)"))
			return
		}
		h(rw, r)
	}
}

func (s *site) status(rw http.ResponseWriter, r *http.Request) {
	cfg := s.config()
	w, berr := s.current()
	now := time.Now()
	out := map[string]any{
		"config_path":  s.configPath(),
		"config_file":  cfg.Path != "",
		"read_only":    cfg.Server.ReadOnly,
		"started":      s.started.Format(time.RFC3339),
		"dry_run":      s.g.dryRun,
		"now":          now.Format(time.RFC3339),
		"timezone":     now.Location().String(),
		"folder":       core.FolderSketches,
		"finished_dir": cfg.CAD.FinishedDir,
		"version":      versionString(),
	}
	if berr != nil {
		out["error"] = berr.Error()
	}
	var checks []map[string]any
	add := func(name string, ok bool, detail, fix string) {
		checks = append(checks, map[string]any{"name": name, "ok": ok, "detail": detail, "fix": fix})
	}
	if _, err := cfg.Claude.APIKey(); err != nil {
		add("Claude API key", false, err.Error(), "set ANTHROPIC_API_KEY (Docker: in .env) or put the key in "+cfg.Claude.APIKeyFile)
	} else {
		add("Claude API key", true, "found; model "+cfg.Claude.Model, "")
	}
	switch cfg.Backend.Kind {
	case "local":
		add("Tablet", true, "local folder "+cfg.Backend.LocalRoot+" (no tablet: set backend.kind = rmapi to use one)", "")
	default:
		host := "reMarkable cloud"
		if cfg.Backend.RmapiHost != "" {
			host = cfg.Backend.RmapiHost
		}
		add("Tablet", true, "rmapi via "+host+" (pair once: see README)", "")
	}
	if cfg.Integration.URL == "" {
		add("Integration", true, "none: events go to "+cfg.Integration.EventsLog, "")
	} else {
		add("Integration", true, cfg.Integration.URL, "")
	}
	out["checks"] = checks
	if w != nil {
		w.mu.Lock()
		hz := map[string]any{"backend": w.backend, "passes": w.passes, "hooks": w.hooks, "running": w.running,
			"poll_interval": orOff(w.interval), "last_error": w.lastErr}
		if !w.lastPass.IsZero() {
			hz["last_pass"] = w.lastPass.Format(time.RFC3339)
		}
		w.mu.Unlock()
		out["watch"] = hz
	}
	writeJSON(rw, 200, out)
}

func (s *site) getSettings(rw http.ResponseWriter, r *http.Request) {
	cfg := s.config()
	path := s.configPath()
	var data []byte
	if b, err := os.ReadFile(path); err == nil {
		data = b
	}
	file, err := config.ParseFile(data)
	if err != nil {
		writeErr(rw, 500, fmt.Errorf("%s: %w", path, err))
		return
	}
	writeJSON(rw, 200, map[string]any{
		"path":      path,
		"read_only": cfg.Server.ReadOnly,
		"fields":    config.Fields(file, cfg, paperloop.ExampleConfig),
	})
}

func (s *site) putSettings(rw http.ResponseWriter, r *http.Request) {
	var req struct {
		Values map[string]any `json:"values"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(rw, 400, err)
		return
	}
	path := s.configPath()
	var data []byte
	if b, err := os.ReadFile(path); err == nil {
		data = b
	}
	c, err := config.ParseFile(data)
	if err != nil {
		writeErr(rw, 400, fmt.Errorf("%s: %w", path, err))
		return
	}
	for id := range req.Values {
		if config.Locked(id) {
			writeErr(rw, http.StatusForbidden, fmt.Errorf("%s can only be changed in %s or the environment, not from the site", id, path))
			return
		}
	}
	if err := config.Apply(&c, req.Values); err != nil {
		writeErr(rw, 400, err)
		return
	}
	if err := config.Save(path, c); err != nil {
		writeErr(rw, 400, err)
		return
	}
	s.mu.Lock()
	s.cfg.Path = path // reload from the file just written
	s.mu.Unlock()
	note := "saved; flows reloading"
	s.restart()
	writeJSON(rw, 200, map[string]any{"ok": true, "path": path, "note": note})
}

func (s *site) run(rw http.ResponseWriter, r *http.Request) {
	w, err := s.current()
	if w == nil {
		writeErr(rw, http.StatusServiceUnavailable, fmt.Errorf("sync is not running: %v", err))
		return
	}
	switch what := r.PathValue("what"); what {
	case "sync":
		queued := w.kick("site")
		writeJSON(rw, http.StatusAccepted, map[string]any{"queued": queued})
	case "template":
		// The blank 3-page sketch template, for duplicating on the tablet.
		cfg := s.config()
		path, err := writeTemplate(cfg)
		if err == nil {
			err = w.flows.Deps().Backend.Upload(r.Context(), path, templateFolder)
		}
		if err != nil {
			writeErr(rw, http.StatusBadGateway, err)
			return
		}
		writeJSON(rw, 200, map[string]any{"uploaded": templateFolder + "/" + pdf.TemplateName})
	default:
		writeErr(rw, 404, fmt.Errorf("unknown action %q", what))
	}
}

func (s *site) catalog() (*catalog.DB, error) {
	return catalog.Open(catalogPath(s.config()))
}

func (s *site) docs(rw http.ResponseWriter, r *http.Request) {
	cat, err := s.catalog()
	if err != nil {
		writeErr(rw, 500, err)
		return
	}
	defer cat.Close()
	rows, err := cat.List(r.Context())
	if err != nil {
		writeErr(rw, 500, err)
		return
	}
	type doc struct {
		Folder, Name, Flow, Status, LastDownload, Next string
		Downloads                                      int
	}
	out := []doc{}
	for _, d := range rows {
		if d.Status == catalog.Gone {
			continue
		}
		last := ""
		if !d.FetchedAt.IsZero() {
			last = d.FetchedAt.Format(time.RFC3339)
		}
		out = append(out, doc{Folder: d.Folder, Name: d.Name, Flow: d.Scope, Status: d.Status,
			Downloads: d.Downloads, LastDownload: last, Next: next(d)})
	}
	writeJSON(rw, 200, map[string]any{"docs": out})
}

func (s *site) docOp(rw http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
		writeErr(rw, 400, errors.New(`want {"name": "..."}`))
		return
	}
	cat, err := s.catalog()
	if err != nil {
		writeErr(rw, 500, err)
		return
	}
	defer cat.Close()
	var n int
	switch r.PathValue("op") {
	case "resync":
		n, err = cat.Resync(r.Context(), req.Name)
	case "ignore":
		n, err = cat.Ignore(r.Context(), req.Name)
	case "unignore":
		n, err = cat.Unignore(r.Context(), req.Name)
	default:
		writeErr(rw, 404, fmt.Errorf("unknown op %q", r.PathValue("op")))
		return
	}
	if err != nil {
		writeErr(rw, 500, err)
		return
	}
	writeJSON(rw, 200, map[string]any{"rows": n})
}

// events returns the last lines of the events log (newest last).
func (s *site) events(rw http.ResponseWriter, r *http.Request) {
	cfg := s.config()
	out := map[string]any{"integration": cfg.Integration.URL, "events": []json.RawMessage{}}
	if cfg.Integration.URL != "" {
		writeJSON(rw, 200, out)
		return
	}
	f, err := os.Open(cfg.Integration.EventsLog)
	if err != nil {
		writeJSON(rw, 200, out)
		return
	}
	defer f.Close()
	var last []json.RawMessage
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		if json.Valid(sc.Bytes()) {
			last = append(last, append(json.RawMessage(nil), sc.Bytes()...))
			if len(last) > 50 {
				last = last[1:]
			}
		}
	}
	out["events"] = last
	writeJSON(rw, 200, out)
}

func writeJSON(rw http.ResponseWriter, code int, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(code)
	json.NewEncoder(rw).Encode(v)
}

func writeErr(rw http.ResponseWriter, code int, err error) {
	writeJSON(rw, code, map[string]any{"error": err.Error()})
}

// ring keeps the last n log lines.
type ring struct {
	mu    sync.Mutex
	n     int
	buf   []string
	carry string
}

func newRing(n int) *ring { return &ring{n: n} }

func (r *ring) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.carry + string(p)
	parts := strings.Split(s, "\n")
	r.carry = parts[len(parts)-1]
	for _, l := range parts[:len(parts)-1] {
		r.buf = append(r.buf, l)
	}
	if len(r.buf) > r.n {
		r.buf = append([]string(nil), r.buf[len(r.buf)-r.n:]...)
	}
	return len(p), nil
}

func (r *ring) lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.buf...)
}
