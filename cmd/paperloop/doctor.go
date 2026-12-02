package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/rahutchinson/paper-loop/internal/backend"
	"github.com/rahutchinson/paper-loop/internal/cad"
	"github.com/rahutchinson/paper-loop/internal/config"
	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/render"
)

// check is one doctor line.
type check struct {
	name   string
	status string // ok | warn | FAIL
	detail string
	fix    string
}

// doctorEnv lets tests replace external lookups.
type doctorEnv struct {
	lookPath func(string) (string, error)
	rmapi    func(cfg config.Config) rmapiProbe
	timeout  time.Duration
}

// rmapiProbe is the part of backend.RMAPI doctor uses.
type rmapiProbe interface {
	Version(ctx context.Context) (string, error)
	List(ctx context.Context, folder string) ([]core.Doc, error)
}

func defaultDoctorEnv() doctorEnv {
	return doctorEnv{
		lookPath: exec.LookPath,
		rmapi: func(cfg config.Config) rmapiProbe {
			return backend.NewRMAPI(backend.RMAPIConfig{Bin: cfg.Backend.RmapiPath, Host: cfg.Backend.RmapiHost, Timeout: 45 * time.Second})
		},
		timeout: 8 * time.Second,
	}
}

func cmdDoctor(ctx context.Context, cfg config.Config, args []string, stdout, _ io.Writer) int {
	checks := doctor(ctx, cfg, defaultDoctorEnv())
	fmt.Fprintf(stdout, "paperloop %s\n\n", versionString())
	return printChecks(stdout, checks)
}

func printChecks(w io.Writer, checks []check) int {
	fails := 0
	for _, c := range checks {
		fmt.Fprintf(w, "%-4s  %-14s %s\n", c.status, c.name, c.detail)
		if c.fix != "" && c.status != "ok" {
			fmt.Fprintf(w, "      %-14s fix: %s\n", "", strings.ReplaceAll(c.fix, "\n", "\n"+strings.Repeat(" ", 26)))
		}
		if c.status == "FAIL" {
			fails++
		}
	}
	if fails > 0 {
		fmt.Fprintf(w, "\n%d check(s) failed.\n", fails)
		return 1
	}
	fmt.Fprintln(w, "\nall required checks passed.")
	return 0
}

func doctor(ctx context.Context, cfg config.Config, env doctorEnv) []check {
	var out []check
	add := func(name, status, detail, fix string) {
		out = append(out, check{name, status, detail, fix})
	}
	src := cfg.Path
	if src == "" {
		src = "built-in defaults (no paperloop.toml found)"
	}
	add("config", "ok", src, "")

	// Backend.
	switch cfg.Backend.Kind {
	case "local":
		if err := writable(cfg.Backend.LocalRoot); err != nil {
			add("backend", "FAIL", "local root "+cfg.Backend.LocalRoot+": "+err.Error(), "create it or set backend.local_root")
		} else {
			add("backend", "warn", "local directory "+cfg.Backend.LocalRoot+" (no tablet involved)",
				"to use a tablet set backend.kind = \"rmapi\" (reMarkable cloud) and optionally backend.rmapi_host (rmfakecloud)")
		}
	case "rmapi":
		target := "reMarkable cloud"
		if cfg.Backend.RmapiHost != "" {
			target = "rmfakecloud at " + cfg.Backend.RmapiHost
		}
		bin, err := env.lookPath(cfg.Backend.RmapiPath)
		if err != nil {
			add("rmapi", "FAIL", fmt.Sprintf("%q not found", cfg.Backend.RmapiPath),
				"install ddvk/rmapi: download rmapi-linux-amd64.tar.gz from https://github.com/ddvk/rmapi/releases into ~/.local/bin,\nor set backend.rmapi_path")
			break
		}
		r := env.rmapi(cfg)
		c, cancel := context.WithTimeout(ctx, 60*time.Second)
		v, verr := r.Version(c)
		cancel()
		if verr != nil {
			v = "version unknown"
		}
		c, cancel = context.WithTimeout(ctx, 60*time.Second)
		_, serr := r.List(c, "/")
		cancel()
		if serr != nil {
			pair := "rmapi"
			if cfg.Backend.RmapiHost != "" {
				pair = "RMAPI_HOST=" + cfg.Backend.RmapiHost + " RMAPI_CONFIG=~/.config/rmapi/rmfakecloud.conf rmapi"
			}
			add("rmapi", "FAIL", fmt.Sprintf("%s (%s) cannot reach %s: %s", bin, v, target, firstLine(serr.Error())),
				"pair it once interactively: run `"+pair+"` and enter the one-time code\n(cloud: https://my.remarkable.com/device/desktop/connect; rmfakecloud: its web UI, Code page)")
		} else {
			add("rmapi", "ok", fmt.Sprintf("%s (%s), authenticated against %s", bin, v, target), "")
		}
	}

	// Renderer: uv, pdftoppm, the Python helper.
	if uv, err := cad.FindUV(""); err != nil {
		add("uv", "FAIL", err.Error(), "curl -LsSf https://astral.sh/uv/install.sh | sh   (installs to ~/.local/bin/uv)")
	} else {
		add("uv", "ok", uv, "")
	}
	if p, err := env.lookPath("pdftoppm"); err != nil {
		add("pdftoppm", "FAIL", "not found (needed to render annotated PDFs)", "sudo apt install poppler-utils")
	} else {
		add("pdftoppm", "ok", p, "")
	}
	if s, err := render.ScriptPath(); err != nil {
		add("render script", "FAIL", err.Error(), "set PAPERLOOP_SCRIPTS=/path/to/scripts (the folder holding render_rm.py)")
	} else {
		add("render script", "ok", s, "")
	}

	// Claude.
	if _, err := cfg.Claude.APIKey(); err != nil {
		add("anthropic key", "FAIL", err.Error(),
			"put the key in "+cfg.Claude.APIKeyFile+" (chmod 600) or set ANTHROPIC_API_KEY in the environment (Docker: in .env);\n`paperloop --dry-run sync` works without one")
	} else {
		add("anthropic key", "ok", "found (model "+cfg.Claude.Model+")", "")
	}

	// Integration.
	if cfg.Integration.URL == "" {
		add("integration", "ok", "none: events go to "+cfg.Integration.EventsLog, "")
	} else if integ, err := newIntegration(cfg); err != nil {
		add("integration", "FAIL", err.Error(), "fix integration.token_file")
	} else {
		// There is nothing to read from an integration, so only check
		// that something answers HTTP there (any status will do).
		_ = integ
		c, cancel := context.WithTimeout(ctx, env.timeout)
		req, _ := http.NewRequestWithContext(c, http.MethodGet, cfg.Integration.URL, nil)
		resp, err := http.DefaultClient.Do(req)
		cancel()
		if err != nil {
			add("integration", "FAIL", cfg.Integration.URL+": "+firstLine(err.Error()), "check integration.url and that the service is up (docs/integration.md)")
		} else {
			resp.Body.Close()
			add("integration", "ok", cfg.Integration.URL+" answers; events go to POST /events", "")
		}
	}

	// Local paths.
	if err := writable(filepath.Dir(cfg.State.Path)); err != nil {
		add("state", "FAIL", cfg.State.Path+": "+err.Error(), "fix permissions or set state.path")
	} else {
		add("state", "ok", cfg.State.Path, "")
	}
	if err := writable(cfg.Work.Dir); err != nil {
		add("work dir", "FAIL", cfg.Work.Dir+": "+err.Error(), "fix permissions or set work.dir")
	} else {
		add("work dir", "ok", cfg.Work.Dir, "")
	}
	if cfg.CAD.FinishedDir != "" {
		if err := writable(cfg.CAD.FinishedDir); err != nil {
			add("finished parts", "FAIL", cfg.CAD.FinishedDir+": "+err.Error(), "create it or set cad.finished_dir")
		} else {
			add("finished parts", "ok", cfg.CAD.FinishedDir, "")
		}
	}
	return out
}

// writable makes dir if needed and checks a file can be created in it.
func writable(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".doctor-*")
	if err != nil {
		return err
	}
	f.Close()
	return os.Remove(f.Name())
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}
