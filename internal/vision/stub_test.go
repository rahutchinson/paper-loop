package vision

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/rahutchinson/paper-loop/internal/core"
)

func TestStubOverridesAndErrors(t *testing.T) {
	sk := core.SketchResult{PartName: "p", Build123d: "pass\n"}
	s := &Stub{Sketch: &sk}
	if r, _ := s.ReadSketch(context.Background(), nil); r != sk {
		t.Errorf("sketch override = %+v", r)
	}
	boom := errors.New("boom")
	s.Err = boom
	if _, err := s.ReviseSketch(context.Background(), nil, sk, "fb"); !errors.Is(err, boom) {
		t.Errorf("err = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewStub().ReadSketch(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled err = %v", err)
	}
}

func TestCannedSketchFollowsContract(t *testing.T) {
	r := CannedSketch()
	if SnakeName(r.PartName) != r.PartName {
		t.Errorf("part name %q not snake_case", r.PartName)
	}
	for _, want := range []string{"OUT_DIR", `PART_NAME = "` + r.PartName + `"`, "export_step", "import_step", "ExportSVG", "# READ", "# ASSUMED"} {
		if !strings.Contains(r.Build123d, want) {
			t.Errorf("canned script lacks %q", want)
		}
	}
	// Syntax-check it with Python if available (no build123d needed).
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not on PATH")
	}
	cmd := exec.Command(py, "-I", "-c", "import ast, sys; ast.parse(sys.stdin.read())")
	cmd.Stdin = strings.NewReader(r.Build123d)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("canned script does not parse: %v\n%s", err, out)
	}
}
