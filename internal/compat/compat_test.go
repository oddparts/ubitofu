// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package compat

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"

	"oddparts.dev/ubitofu/internal/coverage"
)

func TestListMatchesThePins(t *testing.T) {
	l, err := read()
	if err != nil {
		t.Fatal(err)
	}
	if l.Provider != coverage.ProviderVersion {
		t.Errorf("compat.json says provider %s, the tests pin %s", l.Provider, coverage.ProviderVersion)
	}
	data, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	mod, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range mod.Require {
		if r.Mod.Path == "oddparts.dev/go-unifi" && r.Mod.Version != l.GoUnifi {
			t.Errorf("compat.json says go-unifi %s, go.mod %s", l.GoUnifi, r.Mod.Version)
		}
	}
	pinned := regexp.MustCompile(`^ghcr\.io/oddparts/[a-z-]+:(\d+)\.\d+\.\d+-\S+@sha256:[0-9a-f]{64}$`)
	for _, line := range []string{"10", "11"} {
		if m := pinned.FindStringSubmatch(l.Controllers[line]); m == nil || m[1] != line {
			t.Errorf("the image for Network %s is %q", line, l.Controllers[line])
		}
	}
}

// docs/trial.md must start a controller ubitofu does not warn about.
func TestTrialRunsATestedController(t *testing.T) {
	l, err := read()
	if err != nil {
		t.Fatal(err)
	}
	env, err := os.ReadFile("../../trial/.env")
	if err != nil {
		t.Fatal(err)
	}
	if want := "UNIFI_NETWORK_VERSION=" + l.networks()[0] + "\n"; !strings.Contains(string(env), want) {
		t.Errorf("trial/.env does not say %s", want)
	}
}

type answers func() (string, error)

func (a answers) Do(_ context.Context, _, path string, _, out any) error {
	if path != "api/s/default/stat/sysinfo" {
		return errors.New("asked for " + path)
	}
	text, err := a()
	if raw, ok := out.(*json.RawMessage); ok {
		*raw = json.RawMessage(text)
	}
	return err
}

func TestController(t *testing.T) {
	l, err := read()
	if err != nil {
		t.Fatal(err)
	}
	tested := l.networks()
	for _, tt := range []struct{ name, body, version, want string }{
		{"tested", `{"data":[{"version":"` + tested[1] + `"}]}`, tested[1], ""},
		{"newer", `{"data":[{"version":"99.0.1"}]}`, "99.0.1", "99.0.1 is not a version ubitofu is tested with (" + strings.Join(tested, ", ")},
		{"no version", `{"data":[]}`, "", "cannot read the controller's version"},
		{"not JSON", `<html>`, "", "cannot read the controller's version"},
	} {
		version, err := Controller(t.Context(), answers(func() (string, error) { return tt.body, nil }), "default")
		if version != tt.version || (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %q, %v", tt.name, version, err)
		}
	}
	refused := answers(func() (string, error) { return "", errors.New("403") })
	if _, err := Controller(t.Context(), refused, "default"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Error(err)
	}
	var gotPath string
	if _, err := Controller(t.Context(), pathCheck{&gotPath, `{"data":[{"version":"` + tested[1] + `"}]}`}, "a/b?"); err != nil || gotPath != "api/s/a%2Fb%3F/stat/sysinfo" {
		t.Errorf("path = %q, err = %v", gotPath, err)
	}
}

type pathCheck struct {
	path *string
	body string
}

func (p pathCheck) Do(_ context.Context, _, path string, _, out any) error {
	*p.path = path
	if raw, ok := out.(*json.RawMessage); ok {
		*raw = json.RawMessage(p.body)
	}
	return nil
}
