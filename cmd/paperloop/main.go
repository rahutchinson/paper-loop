// Command paperloop turns a hand sketch on a reMarkable tablet into a CAD
// model and a drawing sheet, and marked-up sheets into the next revision.
// See README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/rahutchinson/paper-loop/internal/backend"
	"github.com/rahutchinson/paper-loop/internal/cad"
	"github.com/rahutchinson/paper-loop/internal/catalog"
	"github.com/rahutchinson/paper-loop/internal/config"
	"github.com/rahutchinson/paper-loop/internal/core"
	"github.com/rahutchinson/paper-loop/internal/flows"
	"github.com/rahutchinson/paper-loop/internal/pdf"
	"github.com/rahutchinson/paper-loop/internal/render"
	"github.com/rahutchinson/paper-loop/internal/selftest"
	"github.com/rahutchinson/paper-loop/internal/sources"
	"github.com/rahutchinson/paper-loop/internal/state"
	"github.com/rahutchinson/paper-loop/internal/vision"
)

const usage = `paperloop - sketch on a reMarkable, get a CAD model and a drawing back

usage: paperloop [--config FILE] [--dry-run [--real-claude]] <command> [flags]

commands:
  watch                                   settings site + sync loop (POST /hook/sync runs a pass now; GET /healthz)
  sync                                    one pass over /Sketches: new sketches, marked-up revs, FINAL ticks
  template [--push]                       write the 3-page new-sketch template PDF; --push uploads it to /Sketches/Templates
  docs [--all | resync|ignore|unignore NAME]
                                          what is tracked on the tablet and whether it will be downloaded
  doctor                                  check tools, auth and reachability; print fixes
  selftest [--keep] [--only a,b]          run the loop end to end against fakes (no network)
  version                                 print the version (include it when you report a bug)

global flags (accepted anywhere on the line):
  --config FILE   config file (default: $PAPERLOOP_CONFIG, ./paperloop.toml, ~/.config/paperloop/paperloop.toml)
  --dry-run       stub Claude, print events and uploads instead of sending, record no state
  --real-claude   with --dry-run: call the real Claude API (needs the key) instead of the stub,
                  so you can see what it reads before anything is written
`

// globals are the flags accepted anywhere on the command line.
type globals struct {
	config     string
	dryRun     bool
	realClaude bool // with dryRun: real Claude instead of the stub
}

// splitGlobals pulls --config/--dry-run/--real-claude out of args wherever
// they are.
func splitGlobals(args []string) (globals, []string, error) {
	var g globals
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--dry-run" || a == "-dry-run" || a == "--dry-run=true":
			g.dryRun = true
		case a == "--dry-run=false":
			g.dryRun = false
		case a == "--real-claude" || a == "-real-claude":
			g.realClaude = true
		case a == "--config" || a == "-config":
			if i+1 >= len(args) {
				return g, nil, errors.New("--config needs a file")
			}
			g.config = args[i+1]
			i++
		case strings.HasPrefix(a, "--config=") || strings.HasPrefix(a, "-config="):
			g.config = a[strings.Index(a, "=")+1:]
		default:
			rest = append(rest, a)
		}
	}
	return g, rest, nil
}

func main() {
	log.SetFlags(log.LstdFlags)
	log.SetPrefix("")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, argv []string, stdout, stderr io.Writer) int {
	g, args, err := splitGlobals(argv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if g.realClaude && !g.dryRun {
		fmt.Fprintln(stderr, "paperloop: --real-claude only makes sense with --dry-run (without --dry-run Claude is always real)")
		return 2
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, usage)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	if args[0] == "version" || args[0] == "--version" || args[0] == "-version" {
		fmt.Fprintln(stdout, "paperloop", versionString())
		return 0
	}
	cmd, args := args[0], args[1:]
	if cmd == "selftest" {
		return cmdSelftest(ctx, args, stdout, stderr)
	}
	cfg, err := config.Load(g.config)
	if err != nil {
		fmt.Fprintf(stderr, "paperloop: %v\n", err)
		return 1
	}
	switch cmd {
	case "sync":
		return cmdSync(ctx, cfg, g, args, stdout, stderr)
	case "watch":
		return cmdWatch(ctx, cfg, g, args, stdout, stderr)
	case "doctor":
		return cmdDoctor(ctx, cfg, args, stdout, stderr)
	case "template":
		return cmdTemplate(ctx, cfg, g, args, stdout, stderr)
	case "docs":
		return cmdDocs(ctx, cfg, args, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "paperloop: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
}

// buildOpts say which parts a command needs.
type buildOpts struct {
	needVision bool
	out        io.Writer
}

// build wires real (or dry-run) dependencies from the config.
func build(cfg config.Config, g globals, o buildOpts) (*flows.Flows, error) {
	if o.out == nil {
		o.out = os.Stdout
	}
	be, err := newBackend(cfg)
	if err != nil {
		return nil, err
	}

	var vis core.Vision
	if g.dryRun && !g.realClaude {
		vis = vision.NewStub()
	} else if o.needVision {
		key, err := cfg.Claude.APIKey()
		switch {
		case err != nil && g.realClaude:
			return nil, fmt.Errorf("%w (drop --real-claude to use the stub)", err)
		case err != nil:
			return nil, fmt.Errorf("%w (or run with --dry-run to use the stub)", err)
		default:
			c, err := vision.New(vision.Config{APIKey: key, Model: cfg.Claude.Model, Logf: log.Printf})
			if err != nil {
				return nil, err
			}
			vis = c
		}
	} else {
		vis = noVision{}
	}

	integ, err := newIntegration(cfg)
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(cfg.State.Path), 0o755); err != nil {
		return nil, err
	}
	var st core.State
	fileState, err := state.Open(cfg.State.Path)
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	st = fileState

	// The doc catalog decides what is downloaded; a dry run records nothing.
	var cat *catalog.DB
	if !g.dryRun {
		if cat, err = catalog.Open(catalogPath(cfg)); err != nil {
			return nil, err
		}
	}

	if g.dryRun {
		integ = &flows.DryIntegration{Out: o.out}
		be = &flows.DryBackend{Real: be, Dir: filepath.Join(cfg.Work.Dir, "dry-run"), Out: o.out}
		st = &flows.OverlayState{Base: fileState}
	}

	size, err := pdf.SizeByName(cfg.PDF.Device)
	if err != nil {
		return nil, err
	}
	return flows.New(flows.Deps{
		DryRun:  g.dryRun,
		Backend: be, Renderer: render.New(), Vision: vis, Integration: integ, State: st,
		CAD:         cad.New(cad.Config{Timeout: cfg.CAD.Timeout, WorkRoot: filepath.Join(cfg.Work.Dir, "cad")}),
		WorkDir:     cfg.Work.Dir,
		PDF:         pdf.Options{Size: size},
		Logf:        log.Printf,
		FinishedDir: cfg.CAD.FinishedDir,
		// watch and CLI commands may run at once.
		PassLock: fileState,
		Catalog:  cat,
	})
}

// newIntegration returns the webhook client, or the events log when no
// webhook is configured.
func newIntegration(cfg config.Config) (core.Integration, error) {
	if cfg.Integration.URL == "" {
		return &sources.Log{Path: cfg.Integration.EventsLog}, nil
	}
	tok, err := cfg.Integration.Token()
	if err != nil {
		return nil, err
	}
	return sources.NewWebhook(cfg.Integration.URL, tok), nil
}

// newBackend returns the configured tablet backend.
func newBackend(cfg config.Config) (core.Backend, error) {
	switch cfg.Backend.Kind {
	case "local":
		l, err := backend.NewLocal(cfg.Backend.LocalRoot)
		if err != nil {
			return nil, fmt.Errorf("local backend: %w", err)
		}
		return l, nil
	case "rmapi":
		return backend.NewRMAPI(backend.RMAPIConfig{Bin: cfg.Backend.RmapiPath, Host: cfg.Backend.RmapiHost}), nil
	default:
		return nil, fmt.Errorf("unknown backend.kind %q", cfg.Backend.Kind)
	}
}

// noVision stands in when a command does not need Claude.
type noVision struct{}

var errNoVision = errors.New("paperloop: this command does not use Claude")

func (noVision) ReadSketch(context.Context, []core.Page) (core.SketchResult, error) {
	return core.SketchResult{}, errNoVision
}

func printSummaries(w io.Writer, sums ...flows.Summary) int {
	code := 0
	for _, s := range sums {
		fmt.Fprintln(w, s.String())
		if len(s.Errors) > 0 {
			code = 1
		}
	}
	return code
}

func cmdSync(ctx context.Context, cfg config.Config, g globals, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "paperloop sync: unexpected arguments %v\n", args)
		return 2
	}
	f, err := build(cfg, g, buildOpts{needVision: true, out: stdout})
	if err != nil {
		fmt.Fprintf(stderr, "paperloop: %v\n", err)
		return 1
	}
	sums, err := f.Sync(ctx)
	code := printSummaries(stdout, sums...)
	if err != nil {
		fmt.Fprintf(stderr, "paperloop: %v\n", err)
		return 1
	}
	return code
}

func cmdSelftest(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("selftest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	keep := fs.Bool("keep", false, "keep the temp dir (tablet tree, PDFs, renders) for inspection")
	only := fs.String("only", "", "comma-separated steps to run (sketch,revision,final,alerts,dry-run)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var opt selftest.Options
	opt.Keep = *keep
	if *only != "" {
		opt.Only = strings.Split(*only, ",")
	}
	log.SetOutput(io.Discard)
	defer log.SetOutput(stderr)
	results := selftest.Run(ctx, stdout, opt)
	failed := 0
	for _, r := range results {
		if r.Err != nil {
			failed++
		}
	}
	if len(results) == 0 {
		fmt.Fprintln(stdout, "no steps selected")
		return 2
	}
	if failed > 0 {
		fmt.Fprintf(stdout, "selftest: %d of %d FAILED\n", failed, len(results))
		return 1
	}
	fmt.Fprintf(stdout, "selftest: all %d steps PASS\n", len(results))
	return 0
}
