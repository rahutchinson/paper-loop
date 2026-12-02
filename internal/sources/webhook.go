package sources

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rahutchinson/paper-loop/internal/core"
)

// Webhook implements the contract in docs/integration.md.
type Webhook struct {
	BaseURL string
	Token   string
	HTTP    *http.Client // default: 30 s timeout (uploads get 5 min)
}

var _ core.Integration = (*Webhook)(nil)

func NewWebhook(baseURL, token string) *Webhook {
	return &Webhook{BaseURL: strings.TrimRight(baseURL, "/"), Token: strings.TrimSpace(token)}
}

func (w *Webhook) client(upload bool) *http.Client {
	if w.HTTP != nil {
		return w.HTTP
	}
	if upload {
		return &http.Client{Timeout: 5 * time.Minute}
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (w *Webhook) url(path string, q url.Values) string {
	u := strings.TrimRight(w.BaseURL, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func (w *Webhook) do(req *http.Request, upload bool, out any) error {
	if w.Token != "" {
		req.Header.Set("Authorization", "Bearer "+w.Token)
	}
	return doJSON(w.client(upload), req, "integration", out)
}

func (w *Webhook) Send(ctx context.Context, ev core.Event) (string, error) {
	if strings.TrimSpace(ev.Title) == "" {
		return "", errors.New("integration: event title is required")
	}
	js, err := json.Marshal(ev)
	if err != nil {
		return "", err
	}
	var body io.Reader
	ctype := "application/json"
	if len(ev.Files) == 0 {
		body = bytes.NewReader(js)
	} else {
		for _, f := range ev.Files {
			if _, err := os.Stat(f); err != nil {
				return "", fmt.Errorf("integration: attachment: %w", err)
			}
		}
		// Stream: STEP files can be large.
		pr, pw := io.Pipe()
		mw := multipart.NewWriter(pw)
		ctype = mw.FormDataContentType()
		go func() {
			err := writeMultipart(mw, [][2]string{{"event", string(js)}}, ev.Files)
			if err == nil {
				err = mw.Close()
			}
			pw.CloseWithError(err)
		}()
		body = pr
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url("/events", nil), body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", ctype)
	var out struct {
		Link string `json:"link"`
	}
	if err := w.do(req, len(ev.Files) > 0, &out); err != nil {
		return "", err
	}
	return out.Link, nil
}

// Log appends events as JSON lines when no webhook is set.
type Log struct {
	Path string
	mu   sync.Mutex
}

var _ core.Integration = (*Log)(nil)

func (l *Log) Send(_ context.Context, ev core.Event) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec := struct {
		core.Event
		At    time.Time `json:"at"`
		Files []string  `json:"files,omitempty"`
	}{ev, time.Now(), ev.Files}
	b, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(l.Path), 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(l.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		return "", err
	}
	return "", nil
}

func writeMultipart(mw *multipart.Writer, fields [][2]string, files []string) error {
	for _, kv := range fields {
		if err := mw.WriteField(kv[0], kv[1]); err != nil {
			return err
		}
	}
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		part, err := mw.CreateFormFile("files", filepath.Base(path))
		if err == nil {
			_, err = io.Copy(part, f)
		}
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

type HTTPError struct {
	Service, Method, Path string
	Status                int
	Msg                   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s: %s %s: %d %s", e.Service, e.Method, e.Path, e.Status, e.Msg)
}

func (e *HTTPError) Temporary() bool { return e.Status >= 500 || e.Status == 429 }

// doJSON turns non-2xx into *HTTPError with the server's detail/error message.
func doJSON(c *http.Client, req *http.Request, name string, out any) error {
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("%s: reading response: %w", name, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e struct {
			Detail any    `json:"detail"`
			Error  string `json:"error"`
		}
		msg := strings.TrimSpace(string(b))
		if json.Unmarshal(b, &e) == nil {
			if e.Error != "" {
				msg = e.Error
			} else if e.Detail != nil {
				msg = fmt.Sprint(e.Detail)
			}
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return &HTTPError{Service: name, Method: req.Method, Path: req.URL.Path, Status: resp.StatusCode, Msg: msg}
	}
	if out == nil || len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%s: decoding %s: %w", name, req.URL.Path, err)
	}
	return nil
}
