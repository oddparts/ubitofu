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
	cfg := config.Config{Workdir: t.TempDir(), Site: "default"}
	output := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(output, []byte(strings.Repeat("an older report\n", 1000)), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := s.Reconcile(t.Context(), cfg, options{format: "json", output: output})
	if err != nil || got != (outcome{}) {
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
	_, err := s.Generate(t.Context(), config.Config{Workdir: dir, Site: "default"}, options{format: "human", output: output})
	if err == nil || !strings.Contains(err.Error(), "ubitofu reconcile") {
		t.Errorf("err = %v", err)
	}
}
