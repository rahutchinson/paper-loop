package selftest

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/rahutchinson/paper-loop/internal/cad"
)

// TestSelftest runs the whole self-test (real renderer and build123d via uv).
// It needs uv, pdftoppm and a uv cache or network, so -short skips it.
func TestSelftest(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping end-to-end self-test")
	}
	if _, err := cad.FindUV(""); err != nil {
		t.Skip("uv not installed")
	}
	if _, err := exec.LookPath("pdftoppm"); err != nil {
		t.Skip("pdftoppm not installed")
	}
	var out strings.Builder
	results := Run(context.Background(), &out, Options{})
	if len(results) != 5 {
		t.Fatalf("ran %d steps:\n%s", len(results), out.String())
	}
	for _, r := range results {
		if r.Err != nil {
			t.Errorf("%s: %v", r.Name, r.Err)
		}
	}
	if t.Failed() {
		t.Log(out.String())
	}
}

func TestOnlyFilter(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: needs the renderer")
	}
	if _, err := cad.FindUV(""); err != nil {
		t.Skip("uv not installed")
	}
	var out strings.Builder
	results := Run(context.Background(), &out, Options{Only: []string{"alerts"}})
	if len(results) != 1 || results[0].Name != "alerts" || results[0].Err != nil {
		t.Fatalf("results = %+v\n%s", results, out.String())
	}
}
