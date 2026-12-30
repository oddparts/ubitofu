// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package tofu runs OpenTofu in a module directory and decodes its plan and
// provider schema. It never changes state or configuration.
package tofu

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	maxStdout = 256 << 20
	maxStderr = 1 << 20
	// How long an interrupted tofu gets to release its state lock.
	defaultGrace = 30 * time.Second
)

// Runner runs tofu in one module directory, which it holds locked. Make one
// with Open. It is not safe for concurrent use.
type Runner struct {
	Binary string   // "tofu" when empty
	Env    []string // nil inherits this process's environment

	dir     string
	lock    *os.File
	grace   time.Duration
	secrets []string // seen in plans, cut from later errors
}

// Open locks dir against a second ubitofu and removes the plan and import files
// a killed run left. Call it before reading any .tf file; nothing else needs a lock.
func Open(dir string) (*Runner, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	root := filepath.Join(abs, ".ubitofu")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	// A file, not the directory: NFS cannot lock a directory exclusively.
	lock, err := os.OpenFile(filepath.Join(root, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	r := &Runner{dir: abs, lock: lock}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = r.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another ubitofu is running in %s", dir)
		}
		return nil, fmt.Errorf("lock %s: %w", lock.Name(), err)
	}
	if err := errors.Join(sweep(root), removeImportFile(abs)); err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}

// Close releases the lock, once any tofu still running has exited too.
func (r *Runner) Close() error { return r.lock.Close() }

func sweep(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "plan-") {
			if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// Schema reads the resource schemas of the module's providers.
func (r *Runner) Schema(ctx context.Context) (Schema, error) {
	out, err := r.run(ctx, "providers", "schema", "-json")
	if err != nil {
		return nil, err
	}
	return decodeSchema(out)
}

// Plan refreshes, plans into a private file that is removed again, and decodes it.
func (r *Runner) Plan(ctx context.Context, schema Schema) (Plan, error) {
	return r.plan(ctx, schema, func(string) []string { return nil })
}

// plan runs Plan with more arguments, which may name files in its directory.
// When a -json plan fails, what it had read comes back beside the error.
func (r *Runner) plan(ctx context.Context, schema Schema, more func(dir string) []string) (Plan, error) {
	dir, err := os.MkdirTemp(filepath.Join(r.dir, ".ubitofu"), "plan-")
	if err != nil {
		return Plan{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	file := filepath.Join(dir, "plan")
	// The flag outranks a -refresh=false in TF_CLI_ARGS_plan.
	args := append([]string{"plan", "-input=false", "-refresh=true"}, more(dir)...)
	_, err = r.run(ctx, append(args, "-out="+file)...)
	var failed *planFailed
	if err != nil && (ctx.Err() != nil || !errors.As(err, &failed)) {
		return Plan{}, err
	}
	// tofu writes a plan that failed too, with everything it had read by then.
	plan, showErr := r.Saved(ctx, schema, file)
	return plan, cmp.Or(err, showErr)
}

// Saved decodes a plan file of the module, given by its absolute path.
func (r *Runner) Saved(ctx context.Context, schema Schema, file string) (Plan, error) {
	out, err := r.run(ctx, "show", "-json", file)
	if err != nil {
		return Plan{}, err
	}
	plan, secrets, err := decodePlan(out, schema)
	r.secrets = append(r.secrets, secrets...)
	return plan, err
}

// run returns the standard output of one read-only tofu command.
func (r *Runner) run(ctx context.Context, args ...string) ([]byte, error) {
	name := args[0]
	if name == "providers" && len(args) > 1 {
		name += " " + args[1]
	}
	if name != "plan" && name != "show" && name != "providers schema" {
		return nil, fmt.Errorf("tofu %s: refused, ubitofu only reads", name)
	}
	binary := r.Binary
	if binary == "" {
		binary = "tofu"
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir, cmd.Env = r.dir, r.Env
	// tofu holds the lock too, so it stays held if ubitofu is killed first.
	cmd.ExtraFiles = []*os.File{r.lock}
	// Its own process group, so a Ctrl-C reaches tofu once: a second interrupt
	// makes it quit without releasing the state lock.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = r.grace
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = defaultGrace
	}
	stdout := &capped{max: maxStdout}
	stderr := &tail{max: maxStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
			if cmd.Process != nil {
				// A provider that outlived a killed tofu would keep the lock.
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		}
		said := string(stderr.buf)
		var diags []diagnostic
		if name == "plan" && slices.Contains(args, "-json") {
			diags = diagnostics(stdout.buf.Bytes())
			said = summaries(diags) + said
		}
		err = fmt.Errorf("tofu %s: %w%s", name, err, r.diagnostics(said))
		if len(diags) > 0 {
			err = &planFailed{err, diags}
		}
		return nil, err
	}
	return stdout.buf.Bytes(), nil
}

var (
	ansi        = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	control     = regexp.MustCompile(`[\x00-\x1f\x7f]`)
	urlUserinfo = regexp.MustCompile(`://[^/@\s]+@`)
	// Every input variable, and anything named like a credential.
	secretName = regexp.MustCompile(`(?i)^TF_VAR_|KEY|PASS|TOKEN|SECRET|CREDENTIAL|AUTH`)
)

// diagnostic is one error of a -json run.
type diagnostic struct {
	Severity string `json:"severity"`
	Summary  string `json:"summary"`
	Detail   string `json:"detail"`
	Address  string `json:"address"`
}

// planFailed is a -json plan's error with what tofu said about each object.
type planFailed struct {
	err   error
	diags []diagnostic
}

func (e *planFailed) Error() string { return e.err.Error() }
func (e *planFailed) Unwrap() error { return e.err }

func diagnostics(stdout []byte) []diagnostic {
	var out []diagnostic
	for line := range bytes.Lines(stdout) {
		var message struct {
			Diagnostic diagnostic `json:"diagnostic"`
		}
		if json.Unmarshal(line, &message) == nil && message.Diagnostic.Severity == "error" {
			out = append(out, message.Diagnostic)
		}
	}
	return out
}

// summaries words diagnostics as tofu's text output does.
func summaries(diags []diagnostic) string {
	var out strings.Builder
	for _, d := range diags {
		out.WriteString("Error: " + d.Summary + "\n")
	}
	return out.String()
}

// diagnostics reduces stderr to the error summaries. A diagnostic's body may
// quote configuration or controller values, so it is dropped.
func (r *Runner) diagnostics(stderr string) string {
	env := r.Env
	if env == nil {
		env = os.Environ()
	}
	return Diagnostics(stderr, env, r.secrets...)
}

// Diagnostics is what may be shown of tofu's stderr: its error summaries without
// more, the secrets in env or the credentials in a URL.
func Diagnostics(stderr string, env []string, more ...string) string {
	var summaries []string
	last := ""
	for line := range strings.SplitSeq(stderr, "\n") {
		line = strings.Trim(ansi.ReplaceAllString(line, ""), " \t\r│╷╵")
		if line == "" {
			continue
		}
		last = line
		if summary, ok := strings.CutPrefix(line, "Error: "); ok && !slices.Contains(summaries, summary) {
			summaries = append(summaries, summary)
		}
	}
	if len(summaries) == 0 && last != "" {
		summaries = []string{last}
	}
	secrets := knownSecrets(env, more)
	var out strings.Builder
	for _, line := range summaries[:min(len(summaries), 3)] {
		for _, secret := range secrets {
			line = strings.ReplaceAll(line, secret, "[redacted]")
		}
		line = control.ReplaceAllString(urlUserinfo.ReplaceAllString(line, "://[redacted]@"), " ")
		if runes := []rune(line); len(runes) > 200 {
			line = string(runes[:200])
		}
		out.WriteString("; " + line)
	}
	return out.String()
}

// knownSecrets lists what to cut from a message, longest first. A secret of
// several lines is cut line by line. Very short values would cut ordinary text.
func knownSecrets(env, more []string) []string {
	values := slices.Clone(more)
	for _, entry := range env {
		if name, value, _ := strings.Cut(entry, "="); secretName.MatchString(name) {
			values = append(values, value)
		}
	}
	var out []string
	for _, value := range values {
		for line := range strings.SplitSeq(value, "\n") {
			if line = strings.TrimSpace(line); len(line) >= 4 {
				out = append(out, line)
			}
		}
	}
	slices.SortFunc(out, func(a, b string) int { return len(b) - len(a) })
	return out
}

// capped fails a command whose output is larger than max.
type capped struct {
	buf bytes.Buffer
	max int
}

func (c *capped) Write(p []byte) (int, error) {
	if c.buf.Len()+len(p) > c.max {
		return 0, errors.New("output is too large")
	}
	return c.buf.Write(p)
}

// tail keeps the last max bytes, where tofu puts its errors.
type tail struct {
	buf []byte
	max int
}

func (t *tail) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[:copy(t.buf, t.buf[len(t.buf)-t.max:])]
	}
	return len(p), nil
}
