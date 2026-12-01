// Command integration is a starter paper-loop integration
// (docs/integration.md): every event is printed, and the files that come
// with a "ready" event (STEP, STL, view, script) are saved under -dir, one
// folder per event.
//
//	go run ./examples/integration -listen 127.0.0.1:9000 -dir parts
//
// then in paperloop.toml:
//
//	[integration]
//	url = "http://127.0.0.1:9000"
//
// Replace the body of handle with whatever you want to happen: send a
// notification, copy the STL to your slicer's folder, start a print.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Event is what paper-loop POSTs to /events.
type Event struct {
	Type   string   `json:"type"` // ready | alert
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Tags   []string `json:"tags"`
	Quiet  bool     `json:"quiet"`
	Source *struct {
		Flow string `json:"flow"`
		Doc  string `json:"doc"`
		Page int    `json:"page"`
	} `json:"source"`
}

var unsafe = regexp.MustCompile(`[^A-Za-z0-9._ -]+`)

// safeName keeps a title or file name inside one path element.
func safeName(s string) string {
	s = strings.Trim(unsafe.ReplaceAllString(filepath.Base(s), "_"), ". ")
	if s == "" {
		s = "unnamed"
	}
	return s
}

type server struct {
	dir   string
	token string
}

// handle is called once per event, with its attachments already saved.
func (s *server) handle(ev Event, saved []string) {
	log.Printf("%s: %s", ev.Type, ev.Title)
	for _, f := range saved {
		log.Printf("  saved %s", f)
	}
}

func (s *server) events(w http.ResponseWriter, r *http.Request) {
	if s.token != "" && r.Header.Get("Authorization") != "Bearer "+s.token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var ev Event
	var saved []string
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		// The "event" field comes first, then one "files" part per file.
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if part.FileName() == "" {
				if part.FormName() == "event" {
					if err := json.NewDecoder(part).Decode(&ev); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
				}
				continue
			}
			dst := filepath.Join(s.dir, safeName(ev.Title), safeName(part.FileName()))
			if err := save(dst, part); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			saved = append(saved, dst)
		}
	} else if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&ev); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if ev.Type == "" || strings.TrimSpace(ev.Title) == "" {
		http.Error(w, "type and title are required", http.StatusBadRequest)
		return
	}
	s.handle(ev, saved)
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintln(w, `{}`) // or {"link": "https://..."} to a page about it
}

func save(dst string, r io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func main() {
	listen := flag.String("listen", "127.0.0.1:9000", "address to listen on")
	dir := flag.String("dir", "parts", "where attached files are saved")
	token := flag.String("token", "", "require this bearer token (integration.token_file on the paper-loop side)")
	flag.Parse()
	s := &server{dir: *dir, token: *token}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /events", s.events)
	log.Printf("integration example on http://%s, saving files under %s", *listen, *dir)
	log.Fatal(http.ListenAndServe(*listen, mux))
}
