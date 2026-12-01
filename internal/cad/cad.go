// Package cad runs a model-generated build123d script and collects what it
// produced: a STEP file and a view image (SVG and/or PNG). It then draws
// extra views (front, top, right, second isometric) from the STEP with its
// own views.py, so the rev sheet does not depend on the model's script.
//
// The script is untrusted model output. It is never imported or evaluated in
// this process. Each run gets a fresh temp dir, a minimal environment (no
// API keys) with HOME pointed at that temp dir (so ~/.config/paperloop,
// ~/.rmapi and friends do not resolve to the real files), `python -I`, a
// hard timeout, and the whole process group is killed when the timeout
// fires. That is "safe-ish", not a sandbox: the script still runs as the
// current user with network access, can open files by absolute path (the
// key file, and this process's environment through /proc) and can outlive
// the timeout by starting its own session. The Docker image limits what
// there is to reach; see README "Known limits".
//
// The first run of a Runner warms uv's environment (downloads build123d and
// OCP, hundreds of MB on a cold cache) under its own long timeout, so the
// install never eats into the script's time limit.
package cad

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Pinned versions. build123d 0.13.0 is what the author's 3D-modeling setup
// runs; OCP (its kernel) has no Python 3.14 wheels, hence Python 3.13.
const (
	DefaultBuild123d = "0.13.0"
	DefaultCairoSVG  = "2.8.2"
	DefaultPython    = "3.13"
	DefaultTimeout   = 180 * time.Second
	DefaultMaxOutput = 64 << 10
	// DefaultWarmTimeout bounds the one-time dependency install.
	DefaultWarmTimeout = 20 * time.Minute
)

//go:embed svg2png.py
var svg2pngScript []byte

//go:embed views.py
var viewsScript []byte

// Config controls a Runner. Zero values get sane defaults.
type Config struct {
	UV        string        // uv binary; default: PATH lookup, then ~/.local/bin/uv
	Python    string        // python version for uv --python; default 3.13
	Build123d string        // pinned build123d version
	CairoSVG  string        // pinned cairosvg version (SVG->PNG fallback)
	Timeout   time.Duration // per script run; default 180s
	// WarmTimeout bounds the one-time `uv run --with build123d` install
	// before the first script; default 20m.
	WarmTimeout time.Duration
	WorkRoot    string // parent of per-run temp dirs; default os.TempDir()
	MaxOutput   int    // bytes of stdout/stderr kept (tail); default 64 KiB
	// PNGWidth is the width of PNGs converted from SVG; default 1400.
	PNGWidth int
	// ExtraEnv is appended to the minimal child environment ("K=V").
	ExtraEnv []string
}

// ConvertFunc turns an SVG into a PNG.
type ConvertFunc func(ctx context.Context, svg, png string) error

// Runner executes build123d scripts.
type Runner struct {
	cfg Config

	warmMu sync.Mutex
	warmed bool
	// Convert converts SVG to PNG when the script wrote no PNG. Defaults to
	// rsvg-convert if on PATH, else cairosvg via uv. Replace in tests.
	Convert ConvertFunc
}

// Result is what one run produced. Dir holds everything; call Cleanup when
// the files are no longer needed (after uploading/attaching them).
type Result struct {
	Dir      string // per-run temp dir
	Script   string // path of the script as written
	OutDir   string // $OUT_DIR given to the script
	STEP     string // path to the .step file
	STL      string // path to the .stl mesh for slicing, if the script wrote one
	SVG      string // path to the SVG view, if the script wrote one
	PNG      string // path to the PNG view (written by the script or converted)
	Stdout   string // tail of stdout
	Stderr   string // tail of stderr
	ExitCode int
	Duration time.Duration
	TimedOut bool
	// Views are extra line drawings made from the STEP after the run (front,
	// top, right, second isometric), in that order; only the ones written.
	Views []View
	// ViewsErr says why some or all extra views are missing. It never fails
	// the run: the sheet falls back to the script's own view.
	ViewsErr error
}

// View is one extra drawing of the part.
type View struct {
	Label string // e.g. "Front"
	Path  string // .svg
}

// viewOrder is what views.py writes, with the label printed on the sheet.
var viewOrder = []View{
	{"Front", "front.svg"}, {"Top", "top.svg"}, {"Right", "right.svg"}, {"Iso (opposite corner)", "iso2.svg"},
}

// Cleanup removes the run's temp dir.
func (r *Result) Cleanup() error {
	if r == nil || r.Dir == "" {
		return nil
	}
	return os.RemoveAll(r.Dir)
}

// Stage names where a run failed.
const (
	StageSetup   = "setup"   // our side: temp dir, uv missing (not retryable)
	StageWarm    = "warm"    // installing build123d failed (network/PyPI): temporary, not the script's fault
	StageRun     = "run"     // script exited non-zero (retryable)
	StageTimeout = "timeout" // script exceeded the timeout (retryable)
	StageNoSTEP  = "no-step" // script exited 0 but wrote no valid STEP (retryable)
	StageNoView  = "no-view" // no SVG/PNG view written (retryable)
	StageConvert = "convert" // SVG->PNG conversion failed (not retryable)
)

// RunError describes a failed run. Retryable errors are the model's fault
// and worth one more attempt with Feedback() fed back to Claude.
type RunError struct {
	Stage  string
	Err    error
	Result *Result // partial result (may hold stderr/out dir); never nil from Run
}

func (e *RunError) Error() string {
	return fmt.Sprintf("cad %s: %v", e.Stage, e.Err)
}

func (e *RunError) Unwrap() error { return e.Err }

// Retryable reports whether a corrected script could plausibly succeed.
func (e *RunError) Retryable() bool {
	switch e.Stage {
	case StageRun, StageTimeout, StageNoSTEP, StageNoView:
		return true
	}
	return false
}

// Temporary reports whether the failure is an outage worth retrying later
// unchanged (the dependency install failed).
func (e *RunError) Temporary() bool { return e.Stage == StageWarm }

// Feedback is a short plain-text report suitable for sending back to Claude
// with a request to fix the script.
func (e *RunError) Feedback() string {
	var b strings.Builder
	switch e.Stage {
	case StageRun:
		fmt.Fprintf(&b, "The build123d script failed (exit code %d).", e.Result.ExitCode)
	case StageTimeout:
		fmt.Fprintf(&b, "The build123d script was killed after exceeding the %s time limit. Simplify the geometry.", e.Result.Duration.Round(time.Second))
	case StageNoSTEP:
		b.WriteString("The script exited successfully but wrote no valid .step file into $OUT_DIR. Call export_step(part, os.path.join(os.environ['OUT_DIR'], '<part_name>.step')).")
	case StageNoView:
		b.WriteString("The script wrote a STEP file but no view image (.svg or .png) into $OUT_DIR. Project the part with project_to_viewport and write it with ExportSVG.")
	default:
		b.WriteString(e.Error())
	}
	if s := strings.TrimSpace(tail(e.Result.Stderr, 4000)); s != "" {
		b.WriteString("\n\nstderr (tail):\n")
		b.WriteString(s)
	}
	if s := strings.TrimSpace(tail(e.Result.Stdout, 1500)); s != "" {
		b.WriteString("\n\nstdout (tail):\n")
		b.WriteString(s)
	}
	return b.String()
}

// IsRetryable reports whether err is a RunError worth one retry.
func IsRetryable(err error) bool {
	var re *RunError
	return errors.As(err, &re) && re.Retryable()
}

// Feedback returns RunError.Feedback for err, or err.Error().
func Feedback(err error) string {
	var re *RunError
	if errors.As(err, &re) {
		return re.Feedback()
	}
	if err == nil {
		return ""
	}
	return err.Error()
}

// New returns a Runner with defaults filled in.
func New(cfg Config) *Runner {
	if cfg.Python == "" {
		cfg.Python = DefaultPython
	}
	if cfg.Build123d == "" {
		cfg.Build123d = DefaultBuild123d
	}
	if cfg.CairoSVG == "" {
		cfg.CairoSVG = DefaultCairoSVG
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.MaxOutput <= 0 {
		cfg.MaxOutput = DefaultMaxOutput
	}
	if cfg.PNGWidth <= 0 {
		cfg.PNGWidth = 1400
	}
	if cfg.WarmTimeout <= 0 {
		cfg.WarmTimeout = DefaultWarmTimeout
	}
	r := &Runner{cfg: cfg}
	r.Convert = r.defaultConvert
	return r
}

// Config returns the effective configuration.
func (r *Runner) Config() Config { return r.cfg }

// FindUV resolves the uv binary: explicit path, PATH, then ~/.local/bin/uv.
func FindUV(explicit string) (string, error) {
	if explicit != "" {
		if _, err := os.Stat(explicit); err != nil {
			return "", fmt.Errorf("uv %q: %w", explicit, err)
		}
		return explicit, nil
	}
	if p, err := exec.LookPath("uv"); err == nil {
		return p, nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".local", "bin", "uv")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", errors.New("uv not found (set cad uv path or install uv)")
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// SafeName makes partName usable as a file stem.
func SafeName(partName string) string {
	s := strings.Trim(unsafeName.ReplaceAllString(partName, "_"), "._")
	if s == "" {
		s = "part"
	}
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

// Run writes script to a fresh temp dir and executes it with
// `uv run --with build123d==X python -I script.py`, OUT_DIR set to an empty
// out/ dir. partName is the expected STEP stem (used to prefer
// <partName>.step when several are written). On success the returned
// Result has STEP and PNG set. On failure the error is a *RunError whose
// Result carries stdout/stderr; the caller should Cleanup that too.
func (r *Runner) Run(ctx context.Context, script, partName string) (*Result, error) {
	res := &Result{}
	fail := func(stage string, err error) (*Result, error) {
		return res, &RunError{Stage: stage, Err: err, Result: res}
	}
	uv, err := FindUV(r.cfg.UV)
	if err != nil {
		return fail(StageSetup, err)
	}
	if r.cfg.WorkRoot != "" {
		if err := os.MkdirAll(r.cfg.WorkRoot, 0o755); err != nil {
			return fail(StageSetup, err)
		}
	}
	if err := r.Warm(ctx); err != nil {
		if ctx.Err() != nil {
			return fail(StageSetup, ctx.Err())
		}
		return fail(StageWarm, err)
	}
	dir, err := os.MkdirTemp(r.cfg.WorkRoot, "paperloop-cad-")
	if err != nil {
		return fail(StageSetup, err)
	}
	res.Dir = dir
	res.OutDir = filepath.Join(dir, "out")
	if err := os.Mkdir(res.OutDir, 0o755); err != nil {
		return fail(StageSetup, err)
	}
	res.Script = filepath.Join(dir, "part.py")
	if err := os.WriteFile(res.Script, []byte(script), 0o644); err != nil {
		return fail(StageSetup, err)
	}

	args := []string{"run", "--quiet", "--no-project", "--python", r.cfg.Python,
		"--with", "build123d==" + r.cfg.Build123d,
		"python", "-I", res.Script}
	env := append(childEnv(dir), "OUT_DIR="+res.OutDir)
	env = append(env, r.cfg.ExtraEnv...)

	ex := r.exec(ctx, r.cfg.Timeout, dir, env, uv, args...)
	res.Stdout, res.Stderr = ex.stdout, ex.stderr
	res.ExitCode, res.Duration, res.TimedOut = ex.code, ex.dur, ex.timedOut
	if ex.timedOut {
		return fail(StageTimeout, fmt.Errorf("killed after %s", r.cfg.Timeout))
	}
	if ex.err != nil {
		if ctx.Err() != nil {
			return fail(StageSetup, ctx.Err())
		}
		if ex.code < 0 {
			return fail(StageSetup, ex.err)
		}
		return fail(StageRun, ex.err)
	}

	res.STEP = pickFile(res.OutDir, SafeName(partName), ".step", ".stp")
	if res.STEP == "" || !isSTEP(res.STEP) {
		res.STEP = ""
		return fail(StageNoSTEP, fmt.Errorf("no valid STEP in %s (files: %s)", res.OutDir, listDir(res.OutDir)))
	}
	res.STL = pickFile(res.OutDir, SafeName(partName), ".stl")
	res.PNG = pickFile(res.OutDir, SafeName(partName), ".png")
	res.SVG = pickFile(res.OutDir, SafeName(partName), ".svg")
	if res.PNG == "" && res.SVG == "" {
		return fail(StageNoView, fmt.Errorf("no .svg or .png in %s", res.OutDir))
	}
	if res.PNG == "" {
		png := filepath.Join(dir, strings.TrimSuffix(filepath.Base(res.SVG), ".svg")+".png")
		if err := r.Convert(ctx, res.SVG, png); err != nil {
			return fail(StageConvert, err)
		}
		res.PNG = png
	}
	res.Views, res.ViewsErr = r.views(ctx, uv, res)
	return res, nil
}

// views runs views.py on the run's STEP (same uv, pinned build123d,
// `python -I`, minimal env and timeout as the script) and returns the
// drawings it wrote. The STEP is ours to read; views.py is our code, not the
// model's, so the views do not depend on what the model's script draws.
func (r *Runner) views(ctx context.Context, uv string, res *Result) ([]View, error) {
	dir := filepath.Join(res.Dir, "views")
	out := filepath.Join(dir, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		return nil, err
	}
	helper := filepath.Join(dir, "views.py")
	if err := os.WriteFile(helper, viewsScript, 0o644); err != nil {
		return nil, err
	}
	env := append(childEnv(dir), "OUT_DIR="+out)
	ex := r.exec(ctx, r.cfg.Timeout, dir, env, uv,
		"run", "--quiet", "--no-project", "--python", r.cfg.Python,
		"--with", "build123d=="+r.cfg.Build123d,
		"python", "-I", helper, res.STEP)
	var vs []View
	for _, v := range viewOrder {
		p := filepath.Join(out, v.Path)
		if st, err := os.Stat(p); err == nil && st.Size() > 0 {
			vs = append(vs, View{Label: v.Label, Path: p})
		}
	}
	switch {
	case ex.timedOut:
		return vs, fmt.Errorf("views: killed after %s", r.cfg.Timeout)
	case ex.err != nil:
		return vs, fmt.Errorf("views: %v: %s", ex.err, strings.TrimSpace(tail(ex.stderr, 1000)))
	case len(vs) < len(viewOrder):
		return vs, fmt.Errorf("views: only %d of %d written: %s", len(vs), len(viewOrder), strings.TrimSpace(tail(ex.stderr, 1000)))
	}
	return vs, nil
}

// Warm installs the pinned build123d into uv's cache once per Runner, under
// WarmTimeout, by importing it. A failure is retried on the next call.
func (r *Runner) Warm(ctx context.Context) error {
	r.warmMu.Lock()
	defer r.warmMu.Unlock()
	if r.warmed {
		return nil
	}
	uv, err := FindUV(r.cfg.UV)
	if err != nil {
		return err
	}
	if r.cfg.WorkRoot != "" {
		if err := os.MkdirAll(r.cfg.WorkRoot, 0o755); err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp(r.cfg.WorkRoot, "paperloop-warm-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	ex := r.exec(ctx, r.cfg.WarmTimeout, dir, childEnv(dir), uv,
		"run", "--quiet", "--no-project", "--python", r.cfg.Python,
		"--with", "build123d=="+r.cfg.Build123d,
		"python", "-I", "-c", "import build123d")
	if ex.err != nil {
		return fmt.Errorf("installing build123d==%s with uv (timeout %s): %v: %s", r.cfg.Build123d, r.cfg.WarmTimeout, ex.err, strings.TrimSpace(tail(ex.stderr, 2000)))
	}
	r.warmed = true
	return nil
}

type execResult struct {
	stdout, stderr string
	code           int
	dur            time.Duration
	timedOut       bool
	err            error
}

// exec runs name args in its own process group and kills the whole group
// on timeout or context cancellation.
func (r *Runner) exec(ctx context.Context, timeout time.Duration, dir string, env []string, name string, args ...string) execResult {
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Negative pid: the whole group (uv and the python it spawned).
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = 5 * time.Second
	stdout := &tailBuffer{max: r.cfg.MaxOutput}
	stderr := &tailBuffer{max: r.cfg.MaxOutput}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	start := time.Now()
	err := cmd.Run()
	out := execResult{stdout: stdout.String(), stderr: stderr.String(), dur: time.Since(start), err: err, code: -1}
	if cmd.ProcessState != nil {
		out.code = cmd.ProcessState.ExitCode()
	}
	if err != nil && errors.Is(tctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		out.timedOut = true
	}
	return out
}

// defaultConvert uses rsvg-convert when available, else cairosvg via uv.
func (r *Runner) defaultConvert(ctx context.Context, svg, png string) error {
	width := fmt.Sprint(r.cfg.PNGWidth)
	if rsvg, err := exec.LookPath("rsvg-convert"); err == nil {
		ex := r.exec(ctx, 60*time.Second, filepath.Dir(png), childEnv(filepath.Dir(png)), rsvg,
			"-w", width, "-b", "white", "-o", png, svg)
		if ex.err == nil {
			return nil
		}
	}
	uv, err := FindUV(r.cfg.UV)
	if err != nil {
		return err
	}
	dir := filepath.Dir(png)
	helper := filepath.Join(dir, "svg2png.py")
	if err := os.WriteFile(helper, svg2pngScript, 0o644); err != nil {
		return err
	}
	ex := r.exec(ctx, 120*time.Second, dir, childEnv(dir), uv,
		"run", "--quiet", "--no-project", "--python", r.cfg.Python,
		"--with", "cairosvg=="+r.cfg.CairoSVG,
		"python", "-I", helper, svg, png, width)
	if ex.err != nil {
		return fmt.Errorf("svg2png: %v: %s", ex.err, strings.TrimSpace(tail(ex.stderr, 2000)))
	}
	if st, err := os.Stat(png); err != nil || st.Size() == 0 {
		return fmt.Errorf("svg2png wrote no PNG")
	}
	return nil
}

// envAllow lists variables passed through to scripts. Everything else
// (notably ANTHROPIC_API_KEY and other secrets) is dropped.
var envAllow = []string{
	"PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "LC_CTYPE", "TZ",
	"UV_INDEX_URL", "UV_DEFAULT_INDEX", "UV_OFFLINE", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
}

// childEnv is the environment for model-generated code and its helpers:
// the allowlist, HOME (and so ~) set to the run's temp dir, and uv's cache
// and Python install dirs pinned to their real locations so warm-up is
// reused.
func childEnv(tmp string) []string {
	env := []string{"TMPDIR=" + tmp, "HOME=" + tmp, "PYTHONDONTWRITEBYTECODE=1", "MPLBACKEND=Agg"}
	for _, k := range envAllow {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	cache, py := uvDirs()
	if cache != "" {
		env = append(env, "UV_CACHE_DIR="+cache)
	}
	if py != "" {
		env = append(env, "UV_PYTHON_INSTALL_DIR="+py)
	}
	return env
}

// uvDirs resolves uv's cache and managed-Python dirs as uv itself would for
// the real user (UV_* env, then XDG_*, then ~/.cache, ~/.local/share).
func uvDirs() (cache, python string) {
	home, _ := os.UserHomeDir()
	cache = os.Getenv("UV_CACHE_DIR")
	if cache == "" {
		if x := os.Getenv("XDG_CACHE_HOME"); x != "" {
			cache = filepath.Join(x, "uv")
		} else if home != "" {
			cache = filepath.Join(home, ".cache", "uv")
		}
	}
	python = os.Getenv("UV_PYTHON_INSTALL_DIR")
	if python == "" {
		if x := os.Getenv("XDG_DATA_HOME"); x != "" {
			python = filepath.Join(x, "uv", "python")
		} else if home != "" {
			python = filepath.Join(home, ".local", "share", "uv", "python")
		}
	}
	return cache, python
}

// pickFile returns stem+ext if present, else the largest file with one of
// exts in dir, else "".
func pickFile(dir, stem string, exts ...string) string {
	for _, ext := range exts {
		p := filepath.Join(dir, stem+ext)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p
		}
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	type cand struct {
		path string
		size int64
	}
	var cs []cand
	for _, e := range ents {
		if !e.Type().IsRegular() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		for _, want := range exts {
			if ext == want {
				info, err := e.Info()
				if err == nil {
					cs = append(cs, cand{filepath.Join(dir, e.Name()), info.Size()})
				}
			}
		}
	}
	if len(cs) == 0 {
		return ""
	}
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].size != cs[j].size {
			return cs[i].size > cs[j].size
		}
		return cs[i].path < cs[j].path
	})
	return cs[0].path
}

// isSTEP checks the ISO 10303-21 header.
func isSTEP(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 64)
	n, _ := io.ReadFull(f, head)
	return bytes.HasPrefix(bytes.TrimSpace(head[:n]), []byte("ISO-10303-21"))
}

func listDir(dir string) string {
	ents, _ := os.ReadDir(dir)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}

// tailBuffer keeps the last max bytes written.
type tailBuffer struct {
	max       int
	buf       []byte
	truncated bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.max:]...)
		t.truncated = true
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	if t.truncated {
		return "[...truncated...]\n" + string(t.buf)
	}
	return string(t.buf)
}
