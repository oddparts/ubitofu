// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package tofu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The tests run this test binary as tofu. It does what fakeEnv says and logs
// to the file named by logEnv.
const (
	fakeEnv = "UBITOFU_TEST_TOFU"
	logEnv  = "UBITOFU_TEST_LOG"
	// Set, it runs as a ubitofu planning in that directory.
	holdEnv = "UBITOFU_TEST_HOLD"
)

// Global, so that garbage collection does not close it.
var inheritedLock *os.File

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeEnv); mode != "" {
		os.Exit(fakeTofu(mode, os.Args[1:]))
	}
	if dir := os.Getenv(holdEnv); dir != "" {
		r, err := Open(dir)
		if err != nil {
			os.Exit(1)
		}
		r.Binary = os.Args[0]
		r.Env = append(os.Environ(), fakeEnv+"=wait")
		_, _ = r.Plan(context.Background(), Schema{})
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func logLine(format string, args ...any) {
	f, err := os.OpenFile(os.Getenv(logEnv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer func() { _ = f.Close() }()
	_, _ = fmt.Fprintf(f, format+"\n", args...)
}

func fakeTofu(mode string, args []string) int {
	logLine("%s", strings.Join(args, " "))
	if mode == "imports" {
		return fakeImports(args)
	}
	switch args[0] {
	case "plugin":
		time.Sleep(time.Minute)
	case "providers":
		if mode == "schemafails" {
			fmt.Fprintln(os.Stderr, "Error: provider rejected psk-secret")
			return 1
		}
		_, _ = io.WriteString(os.Stdout, secretSchema)
	case "show":
		_, _ = io.WriteString(os.Stdout, secretPlan)
	case "plan":
		file := strings.TrimPrefix(args[len(args)-1], "-out=")
		info, err := os.Stat(filepath.Dir(file))
		if err != nil {
			return 1
		}
		logLine("dir %o", info.Mode().Perm())
		// Whether tofu was handed the module's lock.
		lock, _ := os.Stat(filepath.Join(filepath.Dir(file), "..", "lock"))
		inheritedLock = os.NewFile(3, "fd 3")
		inherited, _ := inheritedLock.Stat()
		logLine("holds lock %v", os.SameFile(lock, inherited))
		if err := os.WriteFile(file, []byte("plan"), 0o600); err != nil {
			return 1
		}
		switch mode {
		case "fail":
			fmt.Fprint(os.Stderr, "\x1b[31m╷\x1b[0m\n│ Error: login to https://admin:pw@unifi.example failed for env-api-key\n"+
				"│ \n│   password = \"quoted-in-the-body\"\n╵\nError: bad var line-two-of-var\n")
			return 1
		case "nodiagnostic":
			fmt.Fprintln(os.Stderr, "first\npanic near env-api-key")
			return 2
		case "wait", "stubborn":
			interrupt := make(chan os.Signal, 1)
			signal.Notify(interrupt, os.Interrupt)
			logLine("pgrp %v", syscall.Getpgrp() == os.Getpid())
			logLine("pid %d", os.Getpid())
			if mode == "stubborn" {
				// A provider plugin, which holds the lock and outlives tofu.
				plugin := exec.Command(os.Args[0], "plugin")
				if err := plugin.Start(); err != nil {
					return 1
				}
			}
			logLine("started")
			<-interrupt
			logLine("interrupted")
			if mode == "stubborn" {
				time.Sleep(time.Minute)
			}
			fmt.Fprintln(os.Stderr, "Error: execution halted")
			return 1
		}
	}
	return 0
}

func fakeRunner(t *testing.T, mode string) (*Runner, func() string) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "log")
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	r.Binary = binary
	r.Env = append(os.Environ(), fakeEnv+"="+mode, logEnv+"="+log,
		"UNIFI_API_KEY=env-api-key", "TF_VAR_multi=line-one-of-var\nline-two-of-var")
	return r, func() string {
		b, err := os.ReadFile(log)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return string(b)
	}
}

func planDirs(t *testing.T, r *Runner) []string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(r.dir, ".ubitofu", "plan-*"))
	if err != nil {
		t.Fatal(err)
	}
	return dirs
}

func TestPlanRefreshesAndRemovesThePlanFile(t *testing.T) {
	r, log := fakeRunner(t, "ok")
	schema, err := r.Schema(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := r.Plan(t.Context(), schema)
	if err != nil || len(plan.Changes) != 3 {
		t.Fatalf("%v, %v", plan.Changes, err)
	}
	for _, want := range []string{"providers schema -json\nplan -input=false -refresh=true -out=" + r.dir + "/.ubitofu/plan-", "dir 700\nholds lock true\nshow -json "} {
		if !strings.Contains(log(), want) {
			t.Errorf("log lacks %q:\n%s", want, log())
		}
	}
	if left := planDirs(t, r); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestFailuresShowSummariesWithoutSecrets(t *testing.T) {
	for mode, want := range map[string]string{
		"fail":         "tofu plan: exit status 1; login to https://[redacted]@unifi.example failed for [redacted]; bad var [redacted]",
		"nodiagnostic": "tofu plan: exit status 2; panic near [redacted]",
	} {
		r, _ := fakeRunner(t, mode)
		_, err := r.Plan(t.Context(), Schema{})
		if err == nil || err.Error() != want {
			t.Errorf("%s: %v\nwant %s", mode, err, want)
		}
		if left := planDirs(t, r); len(left) != 0 {
			t.Errorf("%s left behind: %v", mode, left)
		}
	}
}

func TestSecretsFromAPlanAreCutFromLaterErrors(t *testing.T) {
	r, _ := fakeRunner(t, "ok")
	if _, err := r.Plan(t.Context(), secretSchemaDecoded(t)); err != nil {
		t.Fatal(err)
	}
	r.Env = append(r.Env, fakeEnv+"=schemafails")
	_, err := r.Schema(t.Context())
	if err == nil || !strings.HasSuffix(err.Error(), "; provider rejected [redacted]") {
		t.Errorf("err = %v", err)
	}
}

func TestCancelInterruptsThenKills(t *testing.T) {
	for _, mode := range []string{"wait", "stubborn"} {
		t.Run(mode, func(t *testing.T) {
			r, log := fakeRunner(t, mode)
			if mode == "stubborn" {
				r.grace = 200 * time.Millisecond
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error)
			go func() {
				_, err := r.Plan(ctx, Schema{})
				done <- err
			}()
			for !strings.Contains(log(), "started") {
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			var err error
			select {
			case err = <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("tofu was not stopped")
			}
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v", err)
			}
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			// The kernel closes a killed process's files a moment later.
			next, err := Open(r.dir)
			for deadline := time.Now().Add(5 * time.Second); err != nil && time.Now().Before(deadline); next, err = Open(r.dir) {
				time.Sleep(10 * time.Millisecond)
			}
			if err != nil {
				t.Fatalf("still locked: %v", err)
			}
			_ = next.Close()
			for _, want := range []string{"pgrp true", "interrupted"} {
				if !strings.Contains(log(), want) {
					t.Errorf("log lacks %q:\n%s", want, log())
				}
			}
			if left := planDirs(t, r); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

func refused(t *testing.T, dir string) {
	t.Helper()
	r, err := Open(dir)
	if err == nil {
		_ = r.Close()
		t.Fatal("a second Open was accepted")
	}
	if want := "another ubitofu is running in " + dir; err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
}

func TestOneRunnerPerModule(t *testing.T) {
	r, _ := fakeRunner(t, "ok")
	refused(t, r.dir)
	// A plan file a killed run left.
	left := filepath.Join(r.dir, ".ubitofu", "plan-killed")
	if err := os.Mkdir(left, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(left, "plan"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused(t, r.dir)
	if got := planDirs(t, r); len(got) != 1 {
		t.Errorf("a refused Open swept: %v", got)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := Open(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	if got := planDirs(t, r); len(got) != 0 {
		t.Errorf("left behind: %v", got)
	}
}

func TestTofuOutlivingUbitofuKeepsTheModuleLocked(t *testing.T) {
	dir, logFile := t.TempDir(), filepath.Join(t.TempDir(), "log")
	ubitofu := exec.Command(os.Args[0])
	ubitofu.Env = append(os.Environ(), holdEnv+"="+dir, logEnv+"="+logFile)
	if err := ubitofu.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ubitofu.Process.Kill() }()
	var tofu int
	for deadline := time.Now().Add(20 * time.Second); tofu == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("tofu did not start")
		}
		b, _ := os.ReadFile(logFile)
		if before, _, ok := strings.Cut(string(b), "\nstarted\n"); ok {
			_, _ = fmt.Sscan(before[strings.LastIndex(before, "pid ")+4:], &tofu)
		}
	}
	defer func() { _ = syscall.Kill(tofu, syscall.SIGKILL) }()
	if err := ubitofu.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = ubitofu.Wait()

	refused(t, dir)
	r := &Runner{dir: dir}
	if got := planDirs(t, r); len(got) != 1 {
		t.Errorf("directories while tofu runs: %v", got)
	}
	if err := syscall.Kill(tofu, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	next, err := Open(dir)
	for deadline := time.Now().Add(20 * time.Second); err != nil && time.Now().Before(deadline); next, err = Open(dir) {
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	if got := planDirs(t, r); len(got) != 0 {
		t.Errorf("left behind: %v", got)
	}
}

func TestMutatingCommandsAreRefused(t *testing.T) {
	r, log := fakeRunner(t, "ok")
	for _, args := range [][]string{{"apply"}, {"destroy"}, {"import"}, {"refresh"}, {"state", "rm"}, {"providers", "lock"}, {"providers"}} {
		if _, err := r.run(t.Context(), args...); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("%v: %v", args, err)
		}
	}
	if log() != "" {
		t.Errorf("tofu was run:\n%s", log())
	}
}

func TestOutputIsBounded(t *testing.T) {
	head := &capped{max: 4}
	if _, err := head.Write([]byte("1234")); err != nil {
		t.Fatal(err)
	}
	if _, err := head.Write([]byte("5")); err == nil {
		t.Error("output over the limit was accepted")
	}
	last := &tail{max: 4}
	for _, s := range []string{"12", "345", "6789ab"} {
		_, _ = last.Write([]byte(s))
	}
	if string(last.buf) != "89ab" {
		t.Errorf("tail = %q", last.buf)
	}
}
