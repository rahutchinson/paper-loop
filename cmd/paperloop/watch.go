package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/rahutchinson/paper-loop/internal/config"
	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/flows"
)

// watcher runs sync passes on webhook triggers and on a poll timer.
type watcher struct {
	sync     func(context.Context) ([]flows.Summary, error)
	interval time.Duration // poll; 0 disables
	debounce time.Duration // wait after a hook for the sync to settle
	backend  string
	out      io.Writer
	flows    *flows.Flows // nil in tests

	trigger chan string

	mu       sync.Mutex
	started  time.Time
	lastPass time.Time
	lastErr  string
	passes   int
	hooks    int
	running  bool
}

func newWatcher() *watcher {
	return &watcher{trigger: make(chan string, 1), debounce: 3 * time.Second, started: time.Now(), out: io.Discard}
}

// kick asks for a pass; triggers that arrive while one is queued coalesce.
func (w *watcher) kick(reason string) bool {
	select {
	case w.trigger <- reason:
		return true
	default:
		return false
	}
}

func (w *watcher) handler() http.Handler {
	mux := http.NewServeMux()
	hook := func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			rw.Header().Set("Allow", "POST")
			http.Error(rw, "POST only", http.StatusMethodNotAllowed)
			return
		}
		// The body (rmfakecloud, curl, a tablet script) is not trusted or
		// needed: any POST just means "something may have synced".
		io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
		w.mu.Lock()
		w.hooks++
		w.mu.Unlock()
		queued := w.kick("hook " + r.URL.Path)
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusAccepted)
		json.NewEncoder(rw).Encode(map[string]any{"queued": queued, "coalesced": !queued})
	}
	mux.HandleFunc("/hook", hook)
	mux.HandleFunc("/hook/sync", hook)
	mux.HandleFunc("/healthz", func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		st := map[string]any{
			"ok": w.lastErr == "", "backend": w.backend, "passes": w.passes, "hooks": w.hooks,
			"running": w.running, "uptime_s": int(time.Since(w.started).Seconds()),
			"poll_interval": w.interval.String(),
		}
		if !w.lastPass.IsZero() {
			st["last_pass"] = w.lastPass.Format(time.RFC3339)
		}
		if w.lastErr != "" {
			st["last_error"] = w.lastErr
		}
		rw.Header().Set("Content-Type", "application/json")
		json.NewEncoder(rw).Encode(st)
	})
	return mux
}

func (w *watcher) pass(ctx context.Context, reason string) {
	w.mu.Lock()
	w.running = true
	w.mu.Unlock()
	start := time.Now()
	sums, err := w.sync(ctx)
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	for _, s := range sums {
		if len(s.Docs) > 0 || len(s.Errors) > 0 {
			fmt.Fprintln(w.out, s.String())
		}
		errs = append(errs, s.Errors...)
	}
	w.mu.Lock()
	w.running = false
	w.passes++
	w.lastPass = time.Now()
	w.lastErr = ""
	if e := errors.Join(errs...); e != nil {
		w.lastErr = e.Error()
	}
	w.mu.Unlock()
	log.Printf("paperloop: pass (%s) done in %s", reason, time.Since(start).Round(time.Millisecond))
}

// loop runs until ctx ends: an initial pass, then hooks and ticks.
func (w *watcher) loop(ctx context.Context) {
	var poll <-chan time.Time
	if w.interval > 0 {
		t := time.NewTicker(w.interval)
		defer t.Stop()
		poll = t.C
	}
	w.pass(ctx, "startup")
	for {
		select {
		case <-ctx.Done():
			return
		case reason := <-w.trigger:
			// Let a burst of sync writes settle, then drain any extra kick.
			select {
			case <-ctx.Done():
				return
			case <-time.After(w.debounce):
			}
			select {
			case <-w.trigger:
			default:
			}
			w.pass(ctx, reason)
		case <-poll:
			w.pass(ctx, "poll")
		}
	}
}

// cmdWatch runs the long-lived server: webhook triggers, the poll loop and
// the settings site, all on server.listen.
// Saving settings on the site reloads the config and rebuilds the flows
// without restarting the process (a changed listen address needs a
// restart). A config that cannot be built (no Claude key yet, say) keeps
// the site up with the error shown, so it can be fixed from there.
func cmdWatch(ctx context.Context, cfg config.Config, g globals, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "paperloop watch: unexpected arguments %v\n", args)
		return 2
	}
	logs := newRing(400)
	log.SetOutput(io.MultiWriter(stderr, logs))
	defer log.SetOutput(stderr)
	out := io.MultiWriter(stdout, logs)

	st := newSite(cfg, g, logs)
	ln, err := net.Listen("tcp", cfg.Server.Listen)
	if err != nil {
		fmt.Fprintf(stderr, "paperloop: listen %s: %v\n", cfg.Server.Listen, err)
		return 1
	}
	srv := &http.Server{Handler: st.handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("paperloop: http: %v", err)
		}
	}()
	log.Printf("paperloop: settings and status on http://%s/ (webhook: POST /hook/sync)", ln.Addr())

	for ctx.Err() == nil {
		runCtx, cancel := context.WithCancel(ctx)
		st.setCancel(cancel)
		cfg := st.config()
		w, err := newWatch(cfg, g, out)
		if err != nil {
			st.setBuild(nil, err)
			log.Printf("paperloop: not syncing: %v. Fix it and restart; the settings site stays up and shows what is missing.", err)
			<-runCtx.Done()
		} else {
			st.setBuild(w, nil)
			log.Printf("paperloop: watching %s via %s; poll every %s", core.FolderSketches, w.backend, orOff(w.interval))
			w.loop(runCtx)
		}
		cancel()
		if ctx.Err() == nil {
			if err := st.reloadConfig(); err != nil {
				log.Printf("paperloop: reload: %v (keeping the previous settings)", err)
			} else {
				log.Printf("paperloop: settings reloaded")
			}
		}
	}
	shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(shut)
	return 0
}

// newWatch builds the flows and a watcher for cfg.
func newWatch(cfg config.Config, g globals, out io.Writer) (*watcher, error) {
	f, err := build(cfg, g, buildOpts{needVision: true, out: out})
	if err != nil {
		return nil, err
	}
	w := newWatcher()
	w.out = out
	w.flows = f
	w.backend = f.Deps().Backend.Name()
	w.interval = cfg.Poll.Interval
	w.sync = f.Sync
	return w, nil
}

func orOff(d time.Duration) string {
	if d <= 0 {
		return "off (webhook only)"
	}
	return d.String()
}
