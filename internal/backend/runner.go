// Package backend implements core.Backend: an rmapi backend that shells out
// to the ddvk/rmapi CLI (reMarkable cloud, or rmfakecloud via RMAPI_HOST) and
// a local backend that mirrors tablet folders as a plain directory tree.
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

// Runner executes one external command. dir is the working directory ("" for
// the current one), env is appended to the inherited environment. Tests swap
// in a fake that returns recorded outputs.
type Runner interface {
	Run(ctx context.Context, dir string, env []string, name string, args ...string) (stdout, stderr []byte, err error)
}

// ExecRunner runs commands with os/exec.
type ExecRunner struct{}

// Run implements Runner.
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

// CmdError is returned when rmapi exits non-zero (or otherwise fails).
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

// output is stdout+stderr, lowercased, for substring matching of rmapi's
// error messages (which go to stderr via its log.Error logger).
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
