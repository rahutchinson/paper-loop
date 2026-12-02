// Package backend moves documents to and from the tablet: rmapi or a local directory tree.
package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Runner runs one external command; tests swap in a fake.
type Runner interface {
	Run(ctx context.Context, dir string, env []string, name string, args ...string) (stdout, stderr []byte, err error)
}

type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = nil // never let rmapi block on an interactive prompt
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if ctx.Err() != nil {
		err = fmt.Errorf("%s: %w", name, ctx.Err())
	}
	return out.Bytes(), errb.Bytes(), err
}

type CmdError struct {
	Args   []string
	Stdout string
	Stderr string
	Err    error
}

func (e *CmdError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		msg = strings.TrimSpace(e.Stdout)
	}
	if len(msg) > 500 {
		msg = msg[:500] + "..."
	}
	return fmt.Sprintf("rmapi %s: %v: %s", strings.Join(e.Args, " "), e.Err, msg)
}

func (e *CmdError) Unwrap() error { return e.Err }

// output is stdout+stderr lowercased; rmapi logs its errors to stderr.
func (e *CmdError) output() string {
	return strings.ToLower(e.Stdout + "\n" + e.Stderr)
}

func cmdErrContains(err error, subs ...string) bool {
	var ce *CmdError
	if !errors.As(err, &ce) {
		return false
	}
	out := ce.output()
	for _, s := range subs {
		if strings.Contains(out, strings.ToLower(s)) {
			return true
		}
	}
	return false
}
