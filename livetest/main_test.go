// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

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
	artifactRoot    string
	pinnedVersion   string // the release ubitofu is tested with
	providerVersion string // what the tests run: that, or a build of providerDir
	providerSum     string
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
	if err := checkoutDirs(); err != nil {
		return 0, err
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
	pinnedVersion = string(found[1])
	providerVersion = pinnedVersion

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
	root, err := filepath.Abs("..")
	if err != nil {
		return 0, err
	}
	if err := goBuild(tmp, root, "-o", tmp+string(filepath.Separator), "./cmd/ubitofu", "./cmd/ubitofu-capture"); err != nil {
		return 0, fmt.Errorf("build ubitofu: %w", err)
	}
	if err := setupProvider(tmp); err != nil {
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

// isOK reports a 2xx answer.
func isOK(status int) bool { return status >= http.StatusOK && status < http.StatusMultipleChoices }
