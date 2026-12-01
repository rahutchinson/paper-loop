// Package fakes provides an in-process stand-in for the integration
// webhook (docs/integration.md). It backs the flows tests and `paperloop
// selftest`, so the real sources.Webhook client is exercised end to end
// without any network.
package fakes

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"

	"github.com/rahutchinson/paper-loop/internal/core"
)

// Post is one event the fake integration received.
type Post struct {
	core.Event
	N     int    // 1-based arrival order
	Files []File // attachments
}

// Kind is the event type (shorthand used by tests).
func (p Post) Kind() string { return p.Type }

// File is one uploaded attachment.
type File struct {
	Name string
	Size int
}

// Integration is a fake integration server. Read Posts after use.
type Integration struct {
	*httptest.Server

	mu        sync.Mutex
	FailPost  bool // POST /events answers 500
	FailPost4 bool // POST /events answers 400
	posts     []Post
}

// New starts a fake integration.
func New() *Integration {
	h := &Integration{}
	h.Server = httptest.NewServer(http.HandlerFunc(h.serve))
	return h
}

// Posts returns a copy of every event received so far.
func (h *Integration) Posts() []Post {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Post(nil), h.posts...)
}

// PostsOfKind returns the events of any of the given types.
func (h *Integration) PostsOfKind(kinds ...string) []Post {
	var out []Post
	for _, p := range h.Posts() {
		for _, k := range kinds {
			if p.Type == k {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

// Reset forgets recorded events.
func (h *Integration) Reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.posts = nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (h *Integration) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/events":
		if h.FailPost {
			writeJSON(w, 500, map[string]any{"error": "fake integration: events disabled"})
			return
		}
		if h.FailPost4 {
			writeJSON(w, 400, map[string]any{"error": "fake integration: rejected"})
			return
		}
		p, err := parseEvent(r)
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		p.N = len(h.posts) + 1
		h.posts = append(h.posts, p)
		writeJSON(w, 201, map[string]any{"link": fmt.Sprintf("%s/e/%d", h.URL, p.N)})
	default:
		writeJSON(w, 404, map[string]any{"error": "not found"})
	}
}

func parseEvent(r *http.Request) (Post, error) {
	var p Post
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		if err := json.NewDecoder(r.Body).Decode(&p.Event); err != nil {
			return p, err
		}
	} else {
		mr, err := r.MultipartReader()
		if err != nil {
			return p, err
		}
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return p, err
			}
			b, err := io.ReadAll(part)
			if err != nil {
				return p, err
			}
			if part.FileName() != "" {
				p.Files = append(p.Files, File{Name: part.FileName(), Size: len(b)})
				continue
			}
			if part.FormName() == "event" {
				if err := json.Unmarshal(b, &p.Event); err != nil {
					return p, err
				}
			}
		}
	}
	if strings.TrimSpace(p.Title) == "" {
		return p, fmt.Errorf("title is required")
	}
	if p.Type == "" {
		return p, fmt.Errorf("type is required")
	}
	return p, nil
}
