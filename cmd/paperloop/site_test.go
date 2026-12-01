package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rahutchinson/paper-loop/internal/config"
)

func siteReq(t *testing.T, h http.Handler, method, path, body string, hdr map[string]string) (int, map[string]any) {
	t.Helper()
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	} else {
		rd = strings.NewReader("")
	}
	r := httptest.NewRequest(method, path, rd)
	r.Host = "127.0.0.1:8793"
	for k, v := range hdr {
		if k == "Host" {
			r.Host = v
			continue
		}
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestSiteSettingsRoundTrip(t *testing.T) {
	dir := isolate(t)
	path := filepath.Join(dir, "cfg", "paperloop.toml")
	t.Setenv("PAPERLOOP_CONFIG", path)
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte("[poll]\ninterval = \"10m\"\n"), 0o600)
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	s := newSite(cfg, globals{}, newRing(10))
	restarted := false
	s.setCancel(func() { restarted = true })
	h := s.handler()

	code, body := siteReq(t, h, "GET", "/api/settings", "", nil)
	if code != 200 || body["path"] != path {
		t.Fatalf("get settings: %d %v", code, body)
	}
	// Writes need the header, and refuse other origins.
	put := `{"values":{"integration.url":"https://example.com/hook","claude.model":"claude-x"}}`
	if code, _ := siteReq(t, h, "PUT", "/api/settings", put, nil); code != 403 {
		t.Fatalf("no header: %d", code)
	}
	if code, _ := siteReq(t, h, "PUT", "/api/settings", put, map[string]string{"X-Paperloop": "1", "Origin": "http://evil.example"}); code != 403 {
		t.Fatalf("cross origin: %d", code)
	}
	code, body = siteReq(t, h, "PUT", "/api/settings", put, map[string]string{"X-Paperloop": "1"})
	if code != 200 || !restarted {
		t.Fatalf("put: %d %v restarted=%v", code, body, restarted)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), `interval = "10m"`) || !strings.Contains(string(b), `model = "claude-x"`) || !strings.Contains(string(b), "example.com/hook") {
		t.Fatalf("file:\n%s", b)
	}
	if err := s.reloadConfig(); err != nil || s.config().Claude.Model != "claude-x" {
		t.Fatalf("reload: %v %+v", err, s.config().Claude)
	}
	// Invalid values are refused and the file is left alone.
	code, body = siteReq(t, h, "PUT", "/api/settings", `{"values":{"pdf.device":"a4"}}`, map[string]string{"X-Paperloop": "1"})
	if code != 400 || !strings.Contains(body["error"].(string), "pdf.device") {
		t.Fatalf("bad put: %d %v", code, body)
	}
	if b2, _ := os.ReadFile(path); string(b2) != string(b) {
		t.Fatal("bad settings were written")
	}
	// Status works without a running watcher and reports why.
	s.setBuild(nil, errors.New("no Anthropic key"))
	code, body = siteReq(t, h, "GET", "/api/status", "", nil)
	if code != 200 || body["error"] != "no Anthropic key" {
		t.Fatalf("status: %d %v", code, body)
	}
	if code, _ := siteReq(t, h, "POST", "/api/run/sync", "", map[string]string{"X-Paperloop": "1"}); code != 503 {
		t.Fatalf("run without watcher: %d", code)
	}
	if code, _ := siteReq(t, h, "GET", "/healthz", "", nil); code != 503 {
		t.Fatalf("healthz without watcher: %d", code)
	}
	// The page is served.
	rec := httptest.NewRecorder()
	idx := httptest.NewRequest("GET", "/", nil)
	idx.Host = "localhost:8793"
	h.ServeHTTP(rec, idx)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<title>paper-loop</title>") {
		t.Fatalf("index: %d", rec.Code)
	}
	// A rebinding page arrives under its own host name: refused, reads
	// included, unless the name is in server.allowed_hosts. The hook and
	// health endpoints answer to any name.
	evil := map[string]string{"Host": "evil.example:8793"}
	for _, p := range []string{"/", "/api/settings", "/api/events", "/api/logs", "/api/status"} {
		if code, _ := siteReq(t, h, "GET", p, "", evil); code != 403 {
			t.Fatalf("GET %s as evil.example: %d", p, code)
		}
	}
	if code, _ := siteReq(t, h, "PUT", "/api/settings", put, map[string]string{"X-Paperloop": "1", "Host": "evil.example:8793", "Origin": "http://evil.example:8793"}); code != 403 {
		t.Fatalf("rebound put: %d", code)
	}
	if code, _ := siteReq(t, h, "GET", "/healthz", "", evil); code != 503 {
		t.Fatalf("healthz by name: %d", code)
	}
	t.Setenv("PAPERLOOP_SERVER_ALLOWED_HOSTS", "paper.lan evil.example")
	s.reloadConfig()
	if code, _ := siteReq(t, h, "GET", "/api/settings", "", evil); code != 200 {
		t.Fatalf("allowed host: %d", code)
	}
	t.Setenv("PAPERLOOP_SERVER_ALLOWED_HOSTS", "")
	s.reloadConfig()
	// Paths, files and server keys are not settable from the site.
	for _, k := range []string{"integration.token_file", "backend.rmapi_path", "cad.finished_dir", "integration.events_log", "server.allowed_hosts", "server.read_only", "backend.rmapi_host"} {
		code, body := siteReq(t, h, "PUT", "/api/settings", `{"values":{"`+k+`":"x"}}`, map[string]string{"X-Paperloop": "1"})
		if code != 403 || !strings.Contains(body["error"].(string), k) {
			t.Fatalf("locked %s: %d %v", k, code, body)
		}
	}
	if b3, _ := os.ReadFile(path); string(b3) != string(b) {
		t.Fatal("a locked key was written")
	}
	// Read-only refuses writes.
	os.WriteFile(path, []byte("[server]\nread_only = true\n"), 0o600)
	s.reloadConfig()
	if code, _ := siteReq(t, h, "PUT", "/api/settings", put, map[string]string{"X-Paperloop": "1"}); code != 403 {
		t.Fatalf("read-only put: %d", code)
	}
}

func TestHostAllowed(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": true, "localhost:8793": true, "LOCALHOST.:8793": true, "127.0.0.1:8793": true,
		"192.168.1.20:8793": true, "[::1]:8793": true, "[fd00::1]": true,
		"evil.example": false, "evil.example:8793": false, "127.0.0.1.evil.example": false, "": false,
		"paper.lan:8793": true, "Paper.LAN": true,
	} {
		if got := hostAllowed(host, "paper.lan"); got != want {
			t.Errorf("hostAllowed(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestRing(t *testing.T) {
	r := newRing(2)
	r.Write([]byte("a\nb"))
	r.Write([]byte("c\nd\n"))
	if got := strings.Join(r.lines(), ","); got != "bc,d" {
		t.Fatalf("lines = %q", got)
	}
}
