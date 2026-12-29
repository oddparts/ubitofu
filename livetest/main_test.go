// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"oddparts.dev/unifi-containers/testkit"
)

const providerSource = "registry.terraform.io/oddparts/unifi"

// line is one controller release the tests run against. Refs are from
// unifi-containers' pins.json.
type line struct {
	opts testkit.Options
}

var lines = map[string]line{
	// The standalone controller: classic login, and the only one with a simple view-only account.
	"10": {testkit.Options{
		Image: "ghcr.io/oddparts/unifi-network:10.6.111-sim@sha256:6aa8dacc2ee2c95a3873cd1fed19c36292ba9ee1a15316e6300832e1fbdbba1f",
		// The demo fleet never informs, and its gateway would take the site's only slot.
		Env: map[string]string{"UNIFI_STDOUT": "true", "TZ": "Etc/UTC", "DEMO_NUM_UAP": "0", "DEMO_NUM_UGW": "0", "DEMO_NUM_USW": "0"},
	}},
	// Network 11 runs only on UniFi OS: API key.
	"11": {testkit.Options{
		Image: "ghcr.io/oddparts/unifi-os-server:11.1.61-uos6.0.24-seeded@sha256:56199c44b76d9f2139602271b013cfd17fdb5cc1b7698e3632a53dc942f0fa50",
		Env:   map[string]string{"container": "docker"},
	}},
}

var (
	lineName        string
	controllers     *testkit.Shared
	ubitofuBin      string
	captureBin      string
	providerVersion string
	artifactRoot    string
	// tofuEnv makes every tofu install the provider from one local mirror.
	tofuEnv []string
)

func TestMain(m *testing.M) {
	code, err := setup(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, "livetest:", err)
		code = 1
	}
	os.Exit(code)
}

func setup(m *testing.M) (int, error) {
	lineName = os.Getenv("UNIFI_LIVE_LINE")
	l, ok := lines[lineName]
	if !ok {
		return 0, errors.New(`UNIFI_LIVE_LINE must be "10" or "11"`)
	}
	if _, err := exec.LookPath("tofu"); err != nil {
		return 0, err
	}
	// testkit skips without docker unless told otherwise.
	if err := errors.Join(os.Setenv("UNIFI_TEST_REQUIRE", "1"), os.Setenv(testkit.SharedEnv, "1")); err != nil {
		return 0, err
	}
	controllers = &testkit.Shared{Options: l.opts, Sites: &sites{}}

	pins, err := os.ReadFile("../tests/controllertest/pins.py")
	if err != nil {
		return 0, err
	}
	found := regexp.MustCompile(`(?m)^PROVIDER_VERSION = "([^"]+)"`).FindSubmatch(pins)
	if found == nil {
		return 0, errors.New("pins.py has no PROVIDER_VERSION")
	}
	providerVersion = string(found[1])

	if artifactRoot, err = filepath.Abs(envOr("UNIFI_LIVE_ARTIFACTS", "artifacts")); err != nil {
		return 0, err
	}
	tmp, err := os.MkdirTemp("", "ubitofu-live-")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	ubitofuBin = filepath.Join(tmp, "ubitofu")
	captureBin = filepath.Join(tmp, "ubitofu-capture")
	build := exec.Command("go", "build", "-o", tmp+string(filepath.Separator), "./cmd/ubitofu", "./cmd/ubitofu-capture")
	build.Dir = ".."
	if out, err := build.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("build ubitofu: %w\n%s", err, out)
	}
	if tofuEnv, err = mirrorProvider(tmp); err != nil {
		return 0, err
	}
	return m.Run(), nil
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func requirements() string {
	return fmt.Sprintf("terraform {\n  required_providers {\n    unifi = {\n      source  = %q\n      version = %q\n    }\n  }\n}\n",
		providerSource, providerVersion)
}

// mirrorProvider downloads the provider once, so that no test depends on the registry.
func mirrorProvider(tmp string) ([]string, error) {
	seed, mirror := filepath.Join(tmp, "seed"), filepath.Join(tmp, "mirror")
	if err := os.MkdirAll(seed, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(seed, "main.tf"), []byte(requirements()), 0o600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "tofu", "providers", "mirror", mirror)
	cmd.Dir = seed
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("tofu providers mirror: %w\n%s", err, out)
	}
	rc := filepath.Join(tmp, "tofu.rc")
	config := fmt.Sprintf("provider_installation {\n  filesystem_mirror {\n    path    = %q\n    include = [%q]\n  }\n}\n",
		mirror, providerSource)
	if err := os.WriteFile(rc, []byte(config), 0o600); err != nil {
		return nil, err
	}
	return []string{"TF_CLI_CONFIG_FILE=" + rc, "TF_IN_AUTOMATION=1"}, nil
}

// isOK reports a 2xx answer.
func isOK(status int) bool { return status >= http.StatusOK && status < http.StatusMultipleChoices }
