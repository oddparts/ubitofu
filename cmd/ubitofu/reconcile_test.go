// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oddparts.dev/ubitofu/internal/config"
	"oddparts.dev/ubitofu/internal/controller"
	"oddparts.dev/ubitofu/internal/report"
)

// emptyController lists nothing anywhere.
type emptyController struct{}

func (emptyController) Do(_ context.Context, _, path string, _, out any) error {
	body := `{"meta":{"rc":"ok"},"data":[]}`
	switch {
	case strings.HasSuffix(path, "global/config/network"):
		body = `{"mdns":true}`
	case strings.HasPrefix(path, "v2/"):
		body = `[]`
	}
	raw, ok := out.(*json.RawMessage)
	if !ok {
		return errors.New("unexpected answer type")
	}
	*raw = []byte(body)
	return nil
}

func TestReconcileCommand(t *testing.T) {
	bin := t.TempDir()
	const tofu = `#!/bin/sh
case "$1" in
providers) echo '{"format_version":"1.0"}' ;;
show) echo '{"format_version":"1.2"}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "tofu"), []byte(tofu), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	s := shell{connect: func(context.Context, *config.Config) (controller.Doer, func(error) bool, error) {
		return emptyController{}, nil, nil
	}}
	cfg := config.Config{Workdir: t.TempDir(), Site: "default", TofuBinary: "custom-tofu"}
	if err := os.WriteFile(filepath.Join(bin, "custom-tofu"), []byte(tofu), 0o700); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(output, []byte(strings.Repeat("an older report\n", 1000)), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := s.Reconcile(t.Context(), cfg, options{format: "json", output: output})
	if err != nil || got != (outcome{}) {
		t.Fatal(got, err)
	}
	// --tofu-binary overrides cfg.TofuBinary.
	cfg.TofuBinary = "missing-tofu"
	if got, err = s.Reconcile(t.Context(), cfg, options{format: "json", output: output, tofuBinary: "custom-tofu"}); err != nil || got != (outcome{}) {
		t.Fatal(got, err)
	}
	data, err := os.ReadFile(output)
	if err != nil || !json.Valid(data) {
		t.Fatalf("%v %s", err, data)
	}
	if _, err := os.Stat(filepath.Join(cfg.Workdir, "COVERAGE.md")); err != nil {
		t.Error(err)
	}
	// A report that cannot be written fails before the run writes.
	cfg.Workdir = t.TempDir()
	if _, err := s.Reconcile(t.Context(), cfg, options{output: filepath.Join(output, "no")}); err == nil {
		t.Error("no error")
	}
	if left, _ := os.ReadDir(cfg.Workdir); len(left) != 0 {
		t.Error("wrote", left)
	}
}

func TestOutcome(t *testing.T) {
	for _, tt := range []struct {
		rep  report.Report
		want outcome
	}{
		{report.Report{}, outcome{}},
		{report.Report{Changed: true}, outcome{pending: true}},
		{report.Report{CoverageChanged: true}, outcome{}},
		{report.Report{Variables: []report.Variable{{Name: "x"}}}, outcome{attention: true}},
		{report.Report{Err: errors.New("x")}, outcome{}},
	} {
		if got := outcomeOf(tt.rep); got != tt.want {
			t.Errorf("%+v: %+v", tt.rep, got)
		}
	}
}

func TestGenerateCommand(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte("resource \"unifi_wlan\" \"a\" {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := shell{connect: func(context.Context, *config.Config) (controller.Doer, func(error) bool, error) {
		return emptyController{}, nil, nil
	}}
	output := filepath.Join(t.TempDir(), "report")
	if err := os.WriteFile(output, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := s.Generate(t.Context(), config.Config{Workdir: dir, Site: "default"}, options{format: "human", output: output})
	if err == nil || !strings.Contains(err.Error(), "ubitofu reconcile") {
		t.Errorf("err = %v", err)
	}
	if data, err := os.ReadFile(output); err != nil || string(data) != "keep" {
		t.Errorf("existing output changed: %q, %v", data, err)
	}
}

func TestOutputSafety(t *testing.T) {
	bin := t.TempDir()
	const tofu = "#!/bin/sh\ncase \"$1\" in\nproviders) echo '{\"format_version\":\"1.0\"}' ;;\nshow) echo '{\"format_version\":\"1.2\"}' ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "tofu"), []byte(tofu), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	t.Run("writes 0600 atomically", func(t *testing.T) {
		outDir := t.TempDir()
		output := filepath.Join(outDir, "report.json")
		if err := os.WriteFile(output, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		s := shell{connect: func(context.Context, *config.Config) (controller.Doer, func(error) bool, error) {
			return emptyController{}, nil, nil
		}}
		cfg := config.Config{Workdir: t.TempDir(), Site: "default"}
		if _, err := s.Reconcile(t.Context(), cfg, options{format: "json", output: output}); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(output)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("mode = %o, want 0600", perm)
		}
		if left, _ := filepath.Glob(filepath.Join(outDir, ".ubitofu-output-*")); len(left) != 0 {
			t.Errorf("temp files left: %v", left)
		}
	})

	t.Run("refuses collisions and symlinks", func(t *testing.T) {
		workdir := t.TempDir()
		otherDir := t.TempDir()
		cfgPath := filepath.Join(otherDir, "ubitofu.toml")
		planPath := filepath.Join(otherDir, "plan.tfplan")
		target := filepath.Join(otherDir, "real.txt")
		if err := os.WriteFile(target, []byte("untouched"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(otherDir, "link.json")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		subDir := filepath.Join(otherDir, "dir")
		if err := os.Mkdir(subDir, 0o700); err != nil {
			t.Fatal(err)
		}
		called := false
		s := shell{connect: func(context.Context, *config.Config) (controller.Doer, func(error) bool, error) {
			called = true
			return emptyController{}, nil, nil
		}}
		cfg := config.Config{Workdir: workdir, Site: "default"}
		for _, bad := range []string{
			filepath.Join(workdir, "main.tf"),
			filepath.Join(workdir, "main.tofu"),
			filepath.Join(workdir, "main.tf.json"),
			filepath.Join(workdir, "main.tofu.json"),
			filepath.Join(workdir, "COVERAGE.md"),
			filepath.Join(workdir, "ubitofu-imports.tf"),
			filepath.Join(workdir, "ubitofu.base.json"),
			filepath.Join(workdir, ".ubitofu", "state"),
			cfgPath,
			planPath,
			link,
			subDir,
		} {
			opts := options{configPath: cfgPath, plan: planPath, format: "json", output: bad}
			if _, err := s.Reconcile(t.Context(), cfg, opts); err == nil {
				t.Errorf("%s: expected error", bad)
			}
		}
		if called {
			t.Error("connect was called for an invalid output path")
		}
		if data, err := os.ReadFile(target); err != nil || string(data) != "untouched" {
			t.Errorf("symlink target changed: %q, %v", data, err)
		}
	})

	t.Run("leaves existing output intact on connect error", func(t *testing.T) {
		output := filepath.Join(t.TempDir(), "report.json")
		if err := os.WriteFile(output, []byte("previous"), 0o600); err != nil {
			t.Fatal(err)
		}
		s := shell{connect: func(context.Context, *config.Config) (controller.Doer, func(error) bool, error) {
			return nil, nil, errors.New("unreachable")
		}}
		cfg := config.Config{Workdir: t.TempDir(), Site: "default"}
		if _, err := s.Reconcile(t.Context(), cfg, options{format: "json", output: output}); err == nil {
			t.Fatal("expected error")
		}
		if data, err := os.ReadFile(output); err != nil || string(data) != "previous" {
			t.Errorf("output changed: %q, %v", data, err)
		}
	})
}
