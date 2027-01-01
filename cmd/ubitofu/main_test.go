// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"oddparts.dev/ubitofu/internal/config"
)

// The tests run this test binary as ubitofu; fakeEnv swaps in a runner.
const (
	mainEnv = "UBITOFU_TEST_MAIN"
	fakeEnv = "UBITOFU_TEST_RUNNER"
)

func TestMain(m *testing.M) {
	if os.Getenv(mainEnv) == "" {
		os.Exit(m.Run())
	}
	if mode := os.Getenv(fakeEnv); mode != "" {
		commands = fake(mode)
	}
	main()
}

type fake string

func (f fake) Reconcile(ctx context.Context, _ config.Config, opts options) (outcome, error) {
	if f == "block" {
		_, _ = os.Stdout.WriteString("running\n")
		<-ctx.Done()
		return outcome{}, ctx.Err()
	}
	if f == "echo" {
		_, _ = os.Stdout.WriteString(strings.Join(opts.allowDelete, ",") + " " + opts.format + " " + opts.output + " " + opts.tofuBinary + "\n")
	}
	return outcome{pending: strings.Contains(string(f), "pending"), attention: strings.Contains(string(f), "attention")}, nil
}

func (f fake) Generate(ctx context.Context, cfg config.Config, opts options) (outcome, error) {
	return f.Reconcile(ctx, cfg, opts)
}

const goodConfig = `controller_url = "https://unifi.example"
site = "default"
api_key_source = "env"
api_key_ref = "UBITOFU_TEST_KEY"
`

func command(t *testing.T, mode string, args ...string) *exec.Cmd {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"ubitofu.toml": goodConfig, "bad.toml": "site = 'x'\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), mainEnv+"=1", fakeEnv+"="+mode, "UBITOFU_TEST_KEY=synthetic")
	return cmd
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0
}

func TestMainExit(t *testing.T) {
	tests := []struct {
		name, mode     string
		args           string
		code           int
		stdout, stderr string
	}{
		{name: "no command", code: 2, stderr: "expected a command"},
		{name: "unknown command", args: "plan", code: 2, stderr: `unknown command "plan"`},
		{name: "removed command", args: "health compare", code: 2, stderr: "health was removed"},
		{name: "unknown flag", args: "reconcile --write", code: 2, stderr: "flag provided but not defined: -write"},
		{name: "flag before command", args: "--dry-run reconcile", code: 2, stderr: "not defined"},
		{name: "positional", args: "generate extra", code: 2, stderr: `unexpected argument "extra"`},
		{name: "removed hold-delete", args: "reconcile --hold-delete a.b", code: 2, stderr: "not defined"},
		{name: "removed released-delete", args: "reconcile --released-delete a.b", code: 2, stderr: "not defined"},
		{name: "dry-run on generate", args: "generate --dry-run", code: 2, stderr: "not defined"},
		{name: "detailed on generate", args: "generate --detailed-exitcode", code: 2, stderr: "not defined"},
		{name: "allow-delete on generate", args: "generate --allow-delete a.b", code: 2, stderr: "not defined"},
		{name: "detailed without dry-run", args: "reconcile --detailed-exitcode", code: 2, stderr: "needs --dry-run"},
		{name: "plan without dry-run", args: "reconcile --plan p", code: 2, stderr: "--plan needs --dry-run"},
		{name: "empty allow-delete", args: "reconcile --allow-delete=", code: 2, stderr: "empty address"},
		{name: "bad format", args: "reconcile --format yaml", code: 2, stderr: "--format must be"},
		{name: "bad timeout", args: "reconcile --timeout soon", code: 2, stderr: "invalid value"},
		{name: "zero timeout", args: "reconcile --timeout 0", code: 2, stderr: "--timeout must be positive"},
		{name: "missing value", args: "reconcile --config", code: 2, stderr: "needs an argument"},
		{name: "help", args: "--help", stdout: "usage:"},
		{name: "short help", args: "-h", stdout: "exit codes:"},
		{name: "command help", args: "reconcile --help", stdout: "--allow-delete address"},
		{name: "version", args: "--version", stdout: "ubitofu dev\n"},
		{name: "command version", args: "generate --version", stdout: "ubitofu dev\n"},
		{name: "missing config", args: "reconcile --config none.toml", code: 2, stderr: "config: open none.toml"},
		{name: "bad config", args: "generate --config bad.toml", code: 2, stderr: "single quotes"},
		{name: "output collides config", args: "reconcile --output ubitofu.toml", code: 2, stderr: "collides with --config"},
		{name: "output collides tf", args: "reconcile --output main.tf", code: 2, stderr: "collides with workdir-managed"},
		{name: "done", mode: "clean", args: "generate"},
		{name: "options arrive", mode: "echo", args: "reconcile --allow-delete a.b --allow-delete c.d --format json --output r.json --tofu-binary terraform", stdout: "a.b,c.d json r.json terraform\n"},
		{name: "pending", mode: "pending", args: "reconcile --dry-run"},
		{name: "pending detailed", mode: "pending", args: "reconcile --dry-run --detailed-exitcode", code: 4},
		{name: "attention", mode: "attention", args: "reconcile", code: 3},
		{name: "attention wins", mode: "pending attention", args: "reconcile --dry-run --detailed-exitcode", code: 3},
		{name: "timeout", mode: "block", args: "reconcile --timeout 10ms", code: 1, stdout: "running", stderr: "deadline exceeded"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			cmd := command(t, tt.mode, strings.Fields(tt.args)...)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if code := exitCode(t, cmd.Run()); code != tt.code {
				t.Errorf("exit %d, want %d; stderr: %s", code, tt.code, &stderr)
			}
			if !strings.Contains(stdout.String(), tt.stdout) {
				t.Errorf("stdout %q lacks %q", &stdout, tt.stdout)
			}
			if !strings.Contains(stderr.String(), tt.stderr) {
				t.Errorf("stderr %q lacks %q", &stderr, tt.stderr)
			}
		})
	}
}

func TestMainSignals(t *testing.T) {
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			var stderr strings.Builder
			cmd := command(t, "block", "reconcile")
			cmd.Stderr = &stderr
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if _, err := bufio.NewReader(stdout).ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, stdout)
			if code := exitCode(t, cmd.Wait()); code != 1 {
				t.Errorf("exit %d, want 1", code)
			}
			if !strings.Contains(stderr.String(), "context canceled") {
				t.Errorf("stderr %q", &stderr)
			}
		})
	}
}
