package cad

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeUV writes a stand-in for uv that logs its argv to $OUT_DIR/../argv
// and runs the "python script" (the last argument) with sh, so test scripts
// are shell.
func fakeUV(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "uv")
	sh := `#!/bin/sh
for a in "$@"; do last="$a"; done
case " $* " in
*" -c import build123d "*)
	# warm-up: log it next to this fake and succeed (or fail on request)
	echo warm >> "$(dirname "$0")/warm.log"
	[ -f "$(dirname "$0")/warm.fail" ] && { echo "pypi unreachable" >&2; exit 1; }
	exit 0 ;;
*"/views/views.py "*)
	# extra views: write them unless asked to fail
	printf '%s\n' "$@" > "$OUT_DIR/../argv"
	[ -f "$(dirname "$0")/views.fail" ] && { echo "Standard_Failure in HLR" >&2; exit 1; }
	for v in front top right iso2; do echo '<svg/>' > "$OUT_DIR/$v.svg"; done
	exit 0 ;;
esac
printf '%s\n' "$@" > "$OUT_DIR/../argv"
exec sh "$last"
`
	if err := os.WriteFile(p, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

const goodStep = "ISO-10303-21;\nHEADER;\nENDSEC;\nEND-ISO-10303-21;\n"

func newFake(t *testing.T, timeout time.Duration) (*Runner, *int) {
	t.Helper()
	r := New(Config{UV: fakeUV(t), Timeout: timeout, WorkRoot: t.TempDir()})
	calls := 0
	r.Convert = func(ctx context.Context, svg, png string) error {
		calls++
		return os.WriteFile(png, []byte("\x89PNG fake"), 0o644)
	}
	return r, &calls
}

func TestRunSuccessSVGConverted(t *testing.T) {
	r, calls := newFake(t, 10*time.Second)
	script := `printf '` + goodStep + `' > "$OUT_DIR/bracket.step"
echo '<svg/>' > "$OUT_DIR/bracket.svg"
echo built`
	res, err := r.Run(context.Background(), script, "bracket")
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, Feedback(err))
	}
	defer res.Cleanup()
	if filepath.Base(res.STEP) != "bracket.step" || filepath.Base(res.SVG) != "bracket.svg" {
		t.Errorf("STEP=%q SVG=%q", res.STEP, res.SVG)
	}
	if *calls != 1 || res.PNG == "" {
		t.Errorf("convert calls=%d PNG=%q", *calls, res.PNG)
	}
	if strings.TrimSpace(res.Stdout) != "built" || res.ExitCode != 0 {
		t.Errorf("stdout=%q code=%d", res.Stdout, res.ExitCode)
	}
	argv, _ := os.ReadFile(filepath.Join(res.Dir, "argv"))
	want := strings.Join([]string{"run", "--quiet", "--no-project", "--python", "3.13",
		"--with", "build123d==" + DefaultBuild123d, "python", "-I", res.Script}, "\n") + "\n"
	if string(argv) != want {
		t.Errorf("argv:\n%s\nwant:\n%s", argv, want)
	}
	if err := res.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(res.Dir); !os.IsNotExist(err) {
		t.Errorf("dir not removed: %v", err)
	}
}

func TestRunExtraViews(t *testing.T) {
	r, _ := newFake(t, 10*time.Second)
	script := `printf '` + goodStep + `' > "$OUT_DIR/p.step"; echo '<svg/>' > "$OUT_DIR/p.svg"`
	res, err := r.Run(context.Background(), script, "p")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Cleanup()
	if res.ViewsErr != nil || len(res.Views) != 4 {
		t.Fatalf("views=%+v err=%v", res.Views, res.ViewsErr)
	}
	var labels []string
	for _, v := range res.Views {
		labels = append(labels, v.Label)
	}
	if strings.Join(labels, ",") != "Front,Top,Right,Iso (opposite corner)" {
		t.Errorf("labels %v", labels)
	}
	argv, _ := os.ReadFile(filepath.Join(res.Dir, "views", "argv"))
	want := strings.Join([]string{"run", "--quiet", "--no-project", "--python", "3.13",
		"--with", "build123d==" + DefaultBuild123d, "python", "-I", filepath.Join(res.Dir, "views", "views.py"), res.STEP}, "\n") + "\n"
	if string(argv) != want {
		t.Errorf("views argv:\n%s\nwant:\n%s", argv, want)
	}

	// A views failure is logged by the caller, never fails the run.
	os.WriteFile(filepath.Join(filepath.Dir(r.cfg.UV), "views.fail"), nil, 0o644)
	res2, err := r.Run(context.Background(), script, "p")
	if err != nil {
		t.Fatalf("views failure failed the run: %v", err)
	}
	defer res2.Cleanup()
	if res2.ViewsErr == nil || len(res2.Views) != 0 || res2.STEP == "" || res2.SVG == "" {
		t.Errorf("views=%+v err=%v", res2.Views, res2.ViewsErr)
	}
	if !strings.Contains(res2.ViewsErr.Error(), "HLR") {
		t.Errorf("ViewsErr %v lacks stderr", res2.ViewsErr)
	}
}

func TestRunPNGFromScriptSkipsConvert(t *testing.T) {
	r, calls := newFake(t, 10*time.Second)
	script := `printf '` + goodStep + `' > "$OUT_DIR/a.stp"
echo png > "$OUT_DIR/view.png"`
	res, err := r.Run(context.Background(), script, "whatever")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Cleanup()
	if *calls != 0 || filepath.Base(res.PNG) != "view.png" || filepath.Base(res.STEP) != "a.stp" {
		t.Errorf("calls=%d PNG=%q STEP=%q", *calls, res.PNG, res.STEP)
	}
}

func TestRunEnvIsMinimal(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-secret")
	t.Setenv("PAPERLOOP_SOMETHING", "x")
	r, _ := newFake(t, 10*time.Second)
	r.cfg.ExtraEnv = []string{"EXTRA=1"}
	script := `env > "$OUT_DIR/../env"
printf '` + goodStep + `' > "$OUT_DIR/p.step"
echo '<svg/>' > "$OUT_DIR/p.svg"`
	res, err := r.Run(context.Background(), script, "p")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Cleanup()
	env, _ := os.ReadFile(filepath.Join(res.Dir, "env"))
	s := string(env)
	if strings.Contains(s, "sk-secret") || strings.Contains(s, "PAPERLOOP_SOMETHING") {
		t.Errorf("secret leaked into env:\n%s", s)
	}
	for _, want := range []string{"OUT_DIR=" + res.OutDir, "TMPDIR=" + res.Dir, "HOME=" + res.Dir, "UV_CACHE_DIR=", "EXTRA=1"} {
		if !strings.Contains(s, want) {
			t.Errorf("env missing %q", want)
		}
	}
}

func TestRunFailureIsRetryableWithStderr(t *testing.T) {
	r, _ := newFake(t, 10*time.Second)
	script := `echo 'Traceback: NameError: name Bx is not defined' >&2; exit 1`
	res, err := r.Run(context.Background(), script, "p")
	defer res.Cleanup()
	var re *RunError
	if !errors.As(err, &re) || re.Stage != StageRun {
		t.Fatalf("err=%v", err)
	}
	if !IsRetryable(err) || res.ExitCode != 1 {
		t.Errorf("retryable=%v code=%d", IsRetryable(err), res.ExitCode)
	}
	fb := Feedback(err)
	if !strings.Contains(fb, "NameError") || !strings.Contains(fb, "exit code 1") {
		t.Errorf("feedback: %s", fb)
	}
}

func TestRunTimeoutKillsProcessGroup(t *testing.T) {
	r, _ := newFake(t, 300*time.Millisecond)
	// A grandchild holding stdout open: without a group kill, Wait would
	// block until WaitDelay (5s) or the sleep ends (30s).
	script := `sleep 30 & sleep 30`
	start := time.Now()
	res, err := r.Run(context.Background(), script, "p")
	defer res.Cleanup()
	if el := time.Since(start); el > 3*time.Second {
		t.Errorf("took %s; group not killed?", el)
	}
	var re *RunError
	if !errors.As(err, &re) || re.Stage != StageTimeout || !res.TimedOut || !re.Retryable() {
		t.Fatalf("err=%v timedOut=%v", err, res.TimedOut)
	}
	if !strings.Contains(re.Feedback(), "time limit") {
		t.Errorf("feedback: %s", re.Feedback())
	}
}

func TestRunParentCancelNotRetryable(t *testing.T) {
	r, _ := newFake(t, 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	res, err := r.Run(ctx, `sleep 30`, "p")
	defer res.Cleanup()
	if err == nil || IsRetryable(err) || res.TimedOut {
		t.Fatalf("err=%v retryable=%v", err, IsRetryable(err))
	}
}

func TestRunMissingOrBadOutputs(t *testing.T) {
	cases := []struct {
		name, script, stage string
	}{
		{"no step", `echo '<svg/>' > "$OUT_DIR/p.svg"`, StageNoSTEP},
		{"bad step", `echo 'not a step' > "$OUT_DIR/p.step"; echo '<svg/>' > "$OUT_DIR/p.svg"`, StageNoSTEP},
		{"no view", `printf '` + goodStep + `' > "$OUT_DIR/p.step"`, StageNoView},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, _ := newFake(t, 10*time.Second)
			res, err := r.Run(context.Background(), c.script, "p")
			defer res.Cleanup()
			var re *RunError
			if !errors.As(err, &re) || re.Stage != c.stage || !re.Retryable() {
				t.Fatalf("err=%v", err)
			}
			if re.Feedback() == "" {
				t.Error("empty feedback")
			}
		})
	}
}

func TestRunConvertFailureNotRetryable(t *testing.T) {
	r, _ := newFake(t, 10*time.Second)
	r.Convert = func(context.Context, string, string) error { return errors.New("no cairo") }
	script := `printf '` + goodStep + `' > "$OUT_DIR/p.step"; echo '<svg/>' > "$OUT_DIR/p.svg"`
	res, err := r.Run(context.Background(), script, "p")
	defer res.Cleanup()
	var re *RunError
	if !errors.As(err, &re) || re.Stage != StageConvert || re.Retryable() {
		t.Fatalf("err=%v", err)
	}
	if res.STEP == "" || res.SVG == "" {
		t.Error("partial result should still carry STEP and SVG")
	}
}

func TestRunUVMissing(t *testing.T) {
	r := New(Config{UV: filepath.Join(t.TempDir(), "nope")})
	_, err := r.Run(context.Background(), "", "p")
	var re *RunError
	if !errors.As(err, &re) || re.Stage != StageSetup || re.Retryable() {
		t.Fatalf("err=%v", err)
	}
}

func TestPickFilePrefersStemThenLargest(t *testing.T) {
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, "small.step"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(d, "big.STEP"), []byte("xxxxx"), 0o644)
	if got := filepath.Base(pickFile(d, "missing", ".step")); got != "big.STEP" {
		t.Errorf("largest: %s", got)
	}
	os.WriteFile(filepath.Join(d, "named.step"), []byte(""), 0o644)
	if got := filepath.Base(pickFile(d, "named", ".step")); got != "named.step" {
		t.Errorf("named: %s", got)
	}
	if pickFile(d, "x", ".png") != "" {
		t.Error("expected no png")
	}
}

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{
		"m3_plate":       "m3_plate",
		"../../etc/pass": "etc_pass",
		"":               "part",
		"a b/c":          "a_b_c",
		"..":             "part",
	} {
		if got := SafeName(in); got != want {
			t.Errorf("SafeName(%q)=%q want %q", in, got, want)
		}
	}
	if len(SafeName(strings.Repeat("a", 200))) != 64 {
		t.Error("not truncated")
	}
}

func TestTailBuffer(t *testing.T) {
	b := &tailBuffer{max: 5}
	b.Write([]byte("abc"))
	if b.String() != "abc" {
		t.Fatal(b.String())
	}
	b.Write([]byte("defgh"))
	if !strings.HasSuffix(b.String(), "defgh") || !strings.Contains(b.String(), "truncated") {
		t.Fatal(b.String())
	}
}

func TestDefaults(t *testing.T) {
	c := New(Config{}).Config()
	if c.Timeout != 180*time.Second || c.Build123d != DefaultBuild123d || c.Python != "3.13" || c.MaxOutput != DefaultMaxOutput {
		t.Errorf("%+v", c)
	}
}

// TestRealBuild123dFixture runs the known-good plate fixture through real uv
// and build123d (first run downloads ~60 packages), converting its SVG view
// to PNG with the default converter.
func TestRealBuild123dFixture(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	if _, err := FindUV(""); err != nil {
		t.Skip("uv not installed")
	}
	script, err := os.ReadFile("testdata/plate.py")
	if err != nil {
		t.Fatal(err)
	}
	r := New(Config{WorkRoot: t.TempDir(), Timeout: 10 * time.Minute})
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	res, err := r.Run(ctx, string(script), "plate")
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, Feedback(err))
	}
	defer res.Cleanup()
	if !isSTEP(res.STEP) || filepath.Base(res.STEP) != "plate.step" {
		t.Errorf("STEP %q", res.STEP)
	}
	if !strings.Contains(res.Stdout, "volume=4309.2") {
		t.Errorf("stdout %q (want 40*22*5 - 2*pi*1.7^2*5 = 4309.2)", res.Stdout)
	}
	png, err := os.ReadFile(res.PNG)
	if err != nil || !bytes.HasPrefix(png, []byte("\x89PNG\r\n\x1a\n")) {
		t.Errorf("PNG %q: %v", res.PNG, err)
	}
	if res.ViewsErr != nil || len(res.Views) != 4 {
		t.Fatalf("views=%+v err=%v", res.Views, res.ViewsErr)
	}
	for _, v := range res.Views {
		b, err := os.ReadFile(v.Path)
		if err != nil || !bytes.Contains(b, []byte("<svg")) || !bytes.Contains(b, []byte("stroke")) {
			t.Errorf("view %s %q: %v (%d bytes)", v.Label, v.Path, err, len(b))
		}
	}
	t.Logf("built in %s: %s, %s (%d bytes), %d extra views", res.Duration, res.STEP, res.PNG, len(png), len(res.Views))
}

// The CAD WorkRoot (<work.dir>/cad) does not exist on a fresh deploy; Run
// must create it rather than fail at setup.
func TestRunCreatesMissingWorkRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "fresh", "cad")
	r := New(Config{UV: fakeUV(t), Timeout: 10 * time.Second, WorkRoot: root})
	r.Convert = func(ctx context.Context, svg, png string) error { return os.WriteFile(png, []byte("png"), 0o644) }
	res, err := r.Run(context.Background(), `printf '`+goodStep+`' > "$OUT_DIR/p.step"; echo '<svg/>' > "$OUT_DIR/p.svg"`, "p")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	res.Cleanup()
}

// Dependencies are installed once, outside the script's timeout; a failed
// install is a temporary (outage) error, not the script's fault.
func TestWarmOnceAndTemporaryOnFailure(t *testing.T) {
	uv := fakeUV(t)
	r := New(Config{UV: uv, Timeout: 10 * time.Second, WorkRoot: t.TempDir()})
	r.Convert = func(ctx context.Context, svg, png string) error { return os.WriteFile(png, []byte("png"), 0o644) }
	script := `printf '` + goodStep + `' > "$OUT_DIR/p.step"; echo '<svg/>' > "$OUT_DIR/p.svg"`
	failFlag := filepath.Join(filepath.Dir(uv), "warm.fail")
	os.WriteFile(failFlag, nil, 0o644)
	res, err := r.Run(context.Background(), script, "p")
	res.Cleanup()
	var re *RunError
	if !errors.As(err, &re) || re.Stage != StageWarm || re.Retryable() || !re.Temporary() {
		t.Fatalf("err = %v", err)
	}
	os.Remove(failFlag)
	for i := 0; i < 2; i++ {
		res, err := r.Run(context.Background(), script, "p")
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		res.Cleanup()
	}
	log, _ := os.ReadFile(filepath.Join(filepath.Dir(uv), "warm.log"))
	if n := strings.Count(string(log), "warm"); n != 2 { // failed once, then once more
		t.Fatalf("warm-ups = %d, want 2", n)
	}
}
