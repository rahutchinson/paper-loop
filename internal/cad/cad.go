// Package cad runs model-written build123d scripts and draws extra views from the STEP.
//
// The script is untrusted. Each run gets a temp dir as HOME, an env allowlist,
// `python -I` and a timeout that kills the process group. Not a sandbox: it
// still has the user's file and network access (see README "Known limits").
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

// OCP (build123d's kernel) has no Python 3.14 wheels, hence 3.13.
const (
	DefaultBuild123d   = "0.13.0"
	DefaultCairoSVG    = "2.8.2"
	DefaultPython      = "3.13"
	DefaultTimeout     = 180 * time.Second
	DefaultMaxOutput   = 64 << 10
	DefaultWarmTimeout = 20 * time.Minute
)

//go:embed svg2png.py
var svg2pngScript []byte

//go:embed views.py
var viewsScript []byte

type Config struct {
	UV        string        // uv binary; default: PATH lookup, then ~/.local/bin/uv
	Python    string        // python version for uv --python; default 3.13
	Build123d string        // pinned build123d version
	CairoSVG  string        // pinned cairosvg version (SVG->PNG fallback)
	Timeout   time.Duration // per script run; default 180s
	// One-time build123d install before the first script; default 20m.
	WarmTimeout time.Duration
	WorkRoot    string // parent of per-run temp dirs; default os.TempDir()
	MaxOutput   int    // bytes of stdout/stderr kept (tail); default 64 KiB
	// default 1400
	PNGWidth int
	// appended to the child env ("K=V")
	ExtraEnv []string
}

type ConvertFunc func(ctx context.Context, svg, png string) error

type Runner struct {
	cfg Config

	warmMu sync.Mutex
	warmed bool
	// Convert is used when the script wrote no PNG; replaceable in tests.
	Convert ConvertFunc
}

// Result is one run's output; Dir holds everything until Cleanup.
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
	// Extra views from the STEP (front, top, right, iso), only those written.
	Views []View
	// ViewsErr never fails the run; the sheet falls back to the script's view.
	ViewsErr error
}

type View struct {
	Label string // e.g. "Front"
	Path  string // .svg
}

var viewOrder = []View{
	{"Front", "front.svg"}, {"Top", "top.svg"}, {"Right", "right.svg"}, {"Iso (opposite corner)", "iso2.svg"},
}

func (r *Result) Cleanup() error {
	if r == nil || r.Dir == "" {
		return nil
	}
	return os.RemoveAll(r.Dir)
}

const (
	StageSetup   = "setup"   // our side: temp dir, uv missing (not retryable)
	StageWarm    = "warm"    // installing build123d failed (network/PyPI): temporary, not the script's fault
	StageRun     = "run"     // script exited non-zero (retryable)
	StageTimeout = "timeout" // script exceeded the timeout (retryable)
	StageNoSTEP  = "no-step" // script exited 0 but wrote no valid STEP (retryable)
	StageNoView  = "no-view" // no SVG/PNG view written (retryable)
	StageConvert = "convert" // SVG->PNG conversion failed (not retryable)
)

// RunError is a failed run. Retryable ones are the script's fault and get one
// more attempt with Feedback() sent to Claude.
type RunError struct {
	Stage  string
	Err    error
	Result *Result // partial result (may hold stderr/out dir); never nil from Run
}

func (e *RunError) Error() string {
	return fmt.Sprintf("cad %s: %v", e.Stage, e.Err)
}

func (e *RunError) Unwrap() error { return e.Err }

func (e *RunError) Retryable() bool {
	switch e.Stage {
	case StageRun, StageTimeout, StageNoSTEP, StageNoView:
		return true
	}
	return false
}

// Temporary: the dependency install failed; retry later unchanged.
func (e *RunError) Temporary() bool { return e.Stage == StageWarm }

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

func IsRetryable(err error) bool {
	var re *RunError
	return errors.As(err, &re) && re.Retryable()
}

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

func (r *Runner) Config() Config { return r.cfg }

// FindUV: explicit path, PATH, then ~/.local/bin/uv.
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

// Run executes script with OUT_DIR set to an empty dir. partName picks the STEP
// when several are written. On failure the *RunError's Result must be cleaned up too.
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

// views draws the extra views with our views.py, so they don't depend on the
// model's script.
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

// Warm installs build123d once per Runner under WarmTimeout, so the download
// never eats into a script's time limit. A failure is retried on the next call.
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

// exec kills the whole process group on timeout or cancel.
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

// envAllow: everything else, notably ANTHROPIC_API_KEY, is dropped.
var envAllow = []string{
	"PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "LC_CTYPE", "TZ",
	"UV_INDEX_URL", "UV_DEFAULT_INDEX", "UV_OFFLINE", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
}

// childEnv points HOME at the temp dir but keeps uv's real cache and Python dirs
// so the warm-up is reused.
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

// uvDirs resolves uv's dirs as uv would for the real user.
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

// pickFile returns stem+ext if present, else the largest file with one of exts.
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
