package vision

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rahutchinson/paper-loop/internal/core"
)

// fakeAPI is an httptest Messages endpoint. Each request is recorded; replies
// are served in order from steps (the last one repeats).
type fakeAPI struct {
	t     *testing.T
	mu    sync.Mutex
	reqs  []recorded
	steps []step
	srv   *httptest.Server
}

type recorded struct {
	Path    string
	Header  http.Header
	Body    map[string]any
	RawBody string
}

type step struct {
	status int
	header map[string]string
	body   string
}

func newFakeAPI(t *testing.T, steps ...step) *fakeAPI {
	f := &fakeAPI{t: t, steps: steps}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body not JSON: %v", err)
		}
		f.mu.Lock()
		f.reqs = append(f.reqs, recorded{Path: r.URL.Path, Header: r.Header.Clone(), Body: body, RawBody: string(raw)})
		i := min(len(f.reqs)-1, len(f.steps)-1)
		s := f.steps[i]
		f.mu.Unlock()
		for k, v := range s.header {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s.status)
		io.WriteString(w, s.body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) requests() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.reqs...)
}

// okReply wraps a JSON payload as the text block of a Messages API reply.
func okReply(t *testing.T, payload any, stop string) step {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	msg := map[string]any{
		"id": "msg_test", "type": "message", "role": "assistant", "model": "claude-opus-5-5",
		"content": []any{
			map[string]any{"type": "thinking", "thinking": "", "signature": "sig"},
			map[string]any{"type": "text", "text": string(b)},
		},
		"stop_reason": stop, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 100, "output_tokens": 50},
	}
	mb, _ := json.Marshal(msg)
	return step{status: 200, body: string(mb)}
}

func errReply(status int, typ string) step {
	return step{status: status, header: map[string]string{"Retry-After-Ms": "1"},
		body: `{"type":"error","error":{"type":"` + typ + `","message":"try later"}}`}
}

func newTestClaude(t *testing.T, f *fakeAPI, mod func(*Config)) *Claude {
	t.Helper()
	cfg := Config{APIKey: "sk-test", BaseURL: f.srv.URL}
	if mod != nil {
		mod(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func writePNG(t *testing.T, dir, name string, w, h int, fill color.Color) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, fill)
		}
	}
	p := filepath.Join(dir, name)
	fh, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	if err := png.Encode(fh, img); err != nil {
		t.Fatal(err)
	}
	return p
}

func testPages(t *testing.T, n int) []core.Page {
	t.Helper()
	dir := t.TempDir()
	var pages []core.Page
	for i := 0; i < n; i++ {
		pages = append(pages, core.Page{DocName: "Inbox", Index: i + 3, PNG: writePNG(t, dir, "p.png"+string(rune('a'+i)), 40, 60, color.White), Hash: "h"})
	}
	return pages
}

func dig(t *testing.T, v any, path ...any) any {
	t.Helper()
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("at %v: not an object: %#v", p, v)
			}
			v = m[k]
		case int:
			a, ok := v.([]any)
			if !ok || k >= len(a) {
				t.Fatalf("at %v: not an array long enough: %#v", p, v)
			}
			v = a[k]
		}
	}
	return v
}

// sketchOK is a minimal valid sketch reply.
var sketchOK = map[string]any{"part_name": "p", "summary": "ok", "dimensions": []any{}, "assumptions": []any{},
	"questions": []any{}, "build123d": "print(1)\n", "final": false}

func TestRetriesOnOverloadedAndRateLimit(t *testing.T) {
	f := newFakeAPI(t,
		errReply(529, "overloaded_error"),
		errReply(429, "rate_limit_error"),
		errReply(503, "api_error"),
		okReply(t, sketchOK, "end_turn"),
	)
	c := newTestClaude(t, f, nil)
	got, err := c.ReadSketch(context.Background(), testPages(t, 1))
	if err != nil {
		t.Fatal(err)
	}
	if got.PartName != "p" {
		t.Errorf("part = %q", got.PartName)
	}
	if n := len(f.requests()); n != 4 {
		t.Errorf("attempts = %d, want 4", n)
	}
}

func TestRetriesExhausted(t *testing.T) {
	f := newFakeAPI(t, errReply(529, "overloaded_error"))
	c := newTestClaude(t, f, func(c *Config) { c.MaxRetries = 2 })
	_, err := c.ReadSketch(context.Background(), testPages(t, 1))
	if err == nil || !strings.Contains(err.Error(), "529") {
		t.Errorf("err = %v", err)
	}
	if n := len(f.requests()); n != 3 {
		t.Errorf("attempts = %d, want 3", n)
	}
}

func TestNoRetryOnBadRequest(t *testing.T) {
	f := newFakeAPI(t, errReply(400, "invalid_request_error"))
	c := newTestClaude(t, f, nil)
	_, err := c.ReadSketch(context.Background(), testPages(t, 1))
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("err = %v", err)
	}
	if n := len(f.requests()); n != 1 {
		t.Errorf("attempts = %d, want 1", n)
	}
}

func TestRefusalAndTruncation(t *testing.T) {
	refusal := okReply(t, map[string]any{}, "refusal")
	refusal.body = strings.Replace(refusal.body, `"stop_sequence":null`, `"stop_sequence":null,"stop_details":{"type":"refusal","category":"cyber","explanation":"no"}`, 1)
	f := newFakeAPI(t, refusal)
	c := newTestClaude(t, f, nil)
	_, err := c.ReadSketch(context.Background(), testPages(t, 1))
	if !errors.Is(err, ErrRefusal) || !strings.Contains(err.Error(), "cyber") {
		t.Errorf("refusal err = %v", err)
	}

	f2 := newFakeAPI(t, okReply(t, map[string]any{"text": "par"}, "max_tokens"))
	c2 := newTestClaude(t, f2, nil)
	_, err = c2.ReadSketch(context.Background(), testPages(t, 1))
	if !errors.Is(err, ErrTruncated) {
		t.Errorf("truncation err = %v", err)
	}
}

func TestBadJSONReply(t *testing.T) {
	s := okReply(t, "x", "end_turn")
	s.body = strings.Replace(s.body, `"text":"\"x\""`, `"text":"not json"`, 1)
	f := newFakeAPI(t, s)
	c := newTestClaude(t, f, nil)
	if _, err := c.ReadSketch(context.Background(), testPages(t, 1)); err == nil || !strings.Contains(err.Error(), "JSON") {
		t.Errorf("err = %v", err)
	}
}

func TestNoFallbacks(t *testing.T) {
	f := newFakeAPI(t, okReply(t, sketchOK, "end_turn"))
	c := newTestClaude(t, f, func(c *Config) { c.NoFallbacks = true; c.Model = "claude-sonnet-5-5"; c.SketchEffort = "medium" })
	if _, err := c.ReadSketch(context.Background(), testPages(t, 1)); err != nil {
		t.Fatal(err)
	}
	r := f.requests()[0]
	if _, ok := r.Body["fallbacks"]; ok {
		t.Error("fallbacks sent with NoFallbacks")
	}
	if strings.Contains(r.Header.Get("Anthropic-Beta"), "fallback") {
		t.Errorf("beta header = %q", r.Header.Get("Anthropic-Beta"))
	}
	if r.Body["model"] != "claude-sonnet-5-5" || dig(t, r.Body, "output_config", "effort") != "medium" {
		t.Errorf("model/effort = %v / %v", r.Body["model"], dig(t, r.Body, "output_config", "effort"))
	}
}

func TestNewRejectsBadEffort(t *testing.T) {
	if _, err := New(Config{SketchEffort: "extreme"}); err == nil {
		t.Error("bad effort accepted")
	}
}

func sketchReply() map[string]any {
	return map[string]any{
		"part_name": "Shelf Bracket v2",
		"summary":   "An L bracket.",
		"dimensions": []any{
			map[string]any{"feature": "leg length", "value_mm": 60, "source": "read"},
			map[string]any{"feature": "thickness", "value_mm": 4, "source": "assumed"},
		},
		"assumptions": []any{"Thickness 4 mm (not written).", ""},
		"questions":   []any{"Are the holes M4?", "Countersunk?"},
		"build123d":   "```python\nimport os\nprint(os.environ['OUT_DIR'])\n```",
	}
}

func TestReadSketch(t *testing.T) {
	f := newFakeAPI(t, okReply(t, sketchReply(), "end_turn"))
	c := newTestClaude(t, f, nil)
	pages := testPages(t, 2)
	got, err := c.ReadSketch(context.Background(), pages)
	if err != nil {
		t.Fatal(err)
	}
	b := f.requests()[0].Body
	if b["max_tokens"] != 32000.0 || dig(t, b, "output_config", "effort") != "high" {
		t.Errorf("max_tokens/effort = %v / %v", b["max_tokens"], dig(t, b, "output_config", "effort"))
	}
	if dig(t, b, "output_config", "format", "schema", "properties", "build123d", "type") != "string" {
		t.Error("sketch schema not sent")
	}
	sys := dig(t, b, "system", 0, "text").(string)
	for _, want := range []string{"build123d", "OUT_DIR", "export_step", "import_step", "ExportSVG", "millimetres", "# ASSUMED"} {
		if !strings.Contains(sys, want) {
			t.Errorf("sketch system prompt lacks %q", want)
		}
	}
	if got.PartName != "shelf_bracket_v2" {
		t.Errorf("part name = %q", got.PartName)
	}
	if got.Build123d != "import os\nprint(os.environ['OUT_DIR'])\n" {
		t.Errorf("script = %q (fence should be stripped)", got.Build123d)
	}
	for _, want := range []string{"An L bracket.", "- leg length: 60 (read)", "- thickness: 4 (assumed)", "Assumptions:\n- Thickness 4 mm (not written)."} {
		if !strings.Contains(got.Summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, got.Summary)
		}
	}
	if got.Questions != "Are the holes M4?\nCountersunk?" {
		t.Errorf("questions = %q", got.Questions)
	}
}

func TestReviseSketchSendsFeedback(t *testing.T) {
	f := newFakeAPI(t, okReply(t, sketchReply(), "end_turn"))
	c := newTestClaude(t, f, nil)
	prev := core.SketchResult{PartName: "bracket", Build123d: "BROKEN_SCRIPT()"}
	if _, err := c.ReviseSketch(context.Background(), testPages(t, 1), prev, "NameError: BROKEN_SCRIPT"); err != nil {
		t.Fatal(err)
	}
	content := dig(t, f.requests()[0].Body, "messages", 0, "content").([]any)
	instr := dig(t, content, len(content)-1, "text").(string)
	for _, want := range []string{"<previous_script>\nBROKEN_SCRIPT()", "<run_feedback>\nNameError: BROKEN_SCRIPT", "bracket"} {
		if !strings.Contains(instr, want) {
			t.Errorf("revise instruction lacks %q:\n%s", want, instr)
		}
	}
}

func TestReadSketchErrors(t *testing.T) {
	r := sketchReply()
	r["build123d"] = "  "
	f := newFakeAPI(t, okReply(t, r, "end_turn"))
	c := newTestClaude(t, f, nil)
	if _, err := c.ReadSketch(context.Background(), testPages(t, 1)); err == nil {
		t.Error("empty script accepted")
	}
	if _, err := c.ReadSketch(context.Background(), nil); err == nil {
		t.Error("no pages accepted")
	}
}

func TestMissingImage(t *testing.T) {
	f := newFakeAPI(t, okReply(t, sketchOK, "end_turn"))
	c := newTestClaude(t, f, nil)
	_, err := c.ReadSketch(context.Background(), []core.Page{{DocName: "x", PNG: "/nonexistent.png"}})
	if err == nil {
		t.Error("missing image accepted")
	}
}

func TestSnakeName(t *testing.T) {
	for in, want := range map[string]string{
		"Shelf Bracket": "shelf_bracket", "shelf_bracket": "shelf_bracket", "  ": "part",
		"3d hook!!": "part_3d_hook", "Ø20 Spacer (v2)": "part_20_spacer_v2",
	} {
		if got := SnakeName(in); got != want {
			t.Errorf("SnakeName(%q) = %q, want %q", in, got, want)
		}
	}
	if n := SnakeName(strings.Repeat("ab_", 40)); len(n) > 60 || strings.HasSuffix(n, "_") {
		t.Errorf("long name = %q", n)
	}
}

// Structured outputs require every object to set additionalProperties false;
// we also list every property as required (nullable instead of optional).
func TestSchemasAreStrict(t *testing.T) {
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			if x["type"] == "object" {
				if x["additionalProperties"] != false {
					t.Errorf("%s: additionalProperties not false", path)
				}
				props := x["properties"].(map[string]any)
				req := x["required"].([]string)
				if len(req) != len(props) {
					t.Errorf("%s: required %v vs %d properties", path, req, len(props))
				}
				for _, k := range req {
					if _, ok := props[k]; !ok {
						t.Errorf("%s: required %q not a property", path, k)
					}
				}
			}
			for k, c := range x {
				walk(path+"."+k, c)
			}
		case []any:
			for i, c := range x {
				walk(path+"["+string(rune('0'+i))+"]", c)
			}
		}
	}
	walk("sketch", sketchSchema)
	// And the schemas marshal (they go on the wire as JSON).
	for _, s := range []map[string]any{sketchSchema} {
		if _, err := json.Marshal(s); err != nil {
			t.Error(err)
		}
	}
}
