// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"oddparts.dev/ubitofu/internal/compat"
	"oddparts.dev/ubitofu/internal/config"
	"oddparts.dev/ubitofu/internal/controller"
	"oddparts.dev/ubitofu/internal/report"
	reconciler "oddparts.dev/ubitofu/internal/run"
)

// connector makes the controller client, and says which of its errors is a 404.
type connector func(context.Context, *config.Config) (controller.Doer, func(error) bool, error)

// shell runs the commands.
type shell struct{ connect connector }

func (s shell) Reconcile(ctx context.Context, cfg config.Config, opts options) (outcome, error) {
	return s.run(ctx, cfg, opts, "reconcile", reconciler.Reconcile)
}

func (s shell) Generate(ctx context.Context, cfg config.Config, opts options) (outcome, error) {
	return s.run(ctx, cfg, opts, report.Generate, reconciler.Generate)
}

func (s shell) run(ctx context.Context, cfg config.Config, opts options, command string,
	do func(context.Context, reconciler.Options) report.Report,
) (outcome, error) {
	target, err := validateOutput(opts, cfg)
	if err != nil {
		return outcome{}, err
	}
	say := func(err error) { fmt.Fprintln(os.Stderr, "ubitofu:", err) }
	rep := report.Report{Command: command, DryRun: opts.dryRun}
	api, notFound, err := s.connect(ctx, &cfg)
	if err != nil {
		rep.Err = err
	} else {
		version, untested := compat.Controller(ctx, api, cfg.Site)
		if version != "" {
			fmt.Fprintln(os.Stderr, "ubitofu: the controller runs UniFi Network", version)
		}
		if untested != nil {
			say(errors.New("warning: " + cfg.Redact(untested.Error())))
		}
		rep = do(ctx, reconciler.Options{
			Config: cfg, Controller: api, NotFound: notFound,
			TofuBinary: cmp.Or(opts.tofuBinary, cfg.TofuBinary),
			DryRun:     opts.dryRun, AllowDelete: opts.allowDelete,
			SavedPlan: opts.plan,
			Warn:      say,
		})
	}
	// Leave any existing --output file intact when the run failed.
	if target != "-" && rep.Err != nil {
		return outcomeOf(rep), rep.Err
	}
	var buf bytes.Buffer
	if err := render(&buf, rep, opts.format); err != nil {
		return outcomeOf(rep), errors.Join(rep.Err, err)
	}
	if target == "-" {
		_, err := os.Stdout.Write(buf.Bytes())
		return outcomeOf(rep), errors.Join(rep.Err, err)
	}
	return outcomeOf(rep), writeAtomic(target, buf.Bytes())
}

func outcomeOf(rep report.Report) outcome {
	return outcome{pending: rep.Exit(true) == exitPending, attention: rep.Exit(false) == exitAttention}
}

func render(buf *bytes.Buffer, rep report.Report, format string) error {
	text := rep.Human()
	if format == "json" {
		var err error
		if text, err = rep.JSON(); err != nil {
			return err
		}
	}
	_, err := buf.Write(text)
	return err
}

func writeAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".ubitofu-output-*")
	if err != nil {
		return err
	}
	temp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(temp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func validateOutput(opts options, cfg config.Config) (string, error) {
	if opts.output == "-" {
		return "-", nil
	}
	if opts.output == "" {
		return "", errors.New("output path must not be empty")
	}
	absOut, err := filepath.Abs(opts.output)
	if err != nil {
		return "", err
	}
	if err := checkOutputTarget(opts.output, absOut); err != nil {
		return "", err
	}
	realDir, err := filepath.EvalSymlinks(filepath.Dir(absOut))
	if err != nil {
		return "", err
	}
	realOut := filepath.Join(realDir, filepath.Base(absOut))
	if err := checkOutputTarget(opts.output, realOut); err != nil {
		return "", err
	}
	if opts.configPath != "" && samePath(realOut, opts.configPath) {
		return "", fmt.Errorf("%s collides with --config", opts.output)
	}
	if opts.plan != "" && samePath(realOut, opts.plan) {
		return "", fmt.Errorf("%s collides with --plan", opts.output)
	}
	if cfg.Workdir != "" {
		if workdir, err := resolveWorkdir(cfg.Workdir); err == nil {
			if rel, err := filepath.Rel(workdir, realOut); err == nil && isWorkdirManaged(rel) {
				return "", fmt.Errorf("%s collides with workdir-managed path %s", opts.output, rel)
			}
		}
	}
	return realOut, nil
}

func checkOutputTarget(display, path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink", display)
	}
	if info.IsDir() {
		return fmt.Errorf("%s is a directory", display)
	}
	return nil
}

func samePath(realOut, other string) bool {
	abs, err := filepath.Abs(other)
	if err != nil {
		return false
	}
	if abs == realOut {
		return true
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		if filepath.Join(dir, filepath.Base(abs)) == realOut {
			return true
		}
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved == realOut
	}
	return false
}

func resolveWorkdir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Join(parent, filepath.Base(abs)), nil
	}
	return abs, nil
}

func isWorkdirManaged(rel string) bool {
	if rel == "." || rel == ".ubitofu" || strings.HasPrefix(rel, ".ubitofu"+string(filepath.Separator)) {
		return true
	}
	if strings.ContainsRune(rel, filepath.Separator) {
		return false
	}
	switch rel {
	case "COVERAGE.md", "ubitofu-imports.tf", "ubitofu.base.json":
		return true
	}
	for _, ext := range []string{".tf", ".tofu", ".tf.json", ".tofu.json"} {
		if strings.HasSuffix(rel, ext) {
			return true
		}
	}
	return false
}
