// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"encoding/json"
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

// line is one controller release the tests run against, in the image that
// internal/compat/compat.json names for it.
type line struct {
	opts testkit.Options
}

var lines = map[string]line{
	// The standalone controller: classic login, and the only one with a simple view-only account.
	"10": {testkit.Options{
		// The demo fleet never informs, and its gateway would take the site's only slot.
		Env: map[string]string{"UNIFI_STDOUT": "true", "TZ": "Etc/UTC", "DEMO_NUM_UAP": "0", "DEMO_NUM_UGW": "0", "DEMO_NUM_USW": "0"},
	}},
	// Network 11 runs only on UniFi OS: API key.
	"11": {testkit.Options{
		Env: map[string]string{"container": "docker"},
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
	images, err := os.ReadFile("../internal/compat/compat.json")
	if err != nil {
		return 0, err
	}
	var tested struct{ Controllers map[string]string }
	if err := json.Unmarshal(images, &tested); err != nil {
		return 0, err
	}
	// UNIFI_LIVE_IMAGE is an image to test instead, such as an early release built locally.
	if l.opts.Image = envOr("UNIFI_LIVE_IMAGE", tested.Controllers[lineName]); l.opts.Image == "" {
		return 0, errors.New("compat.json has no image for line " + lineName)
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
