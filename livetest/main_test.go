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
	"strings"
	"testing"

	"oddparts.dev/unifi-containers/testkit"
)

const providerSource = "registry.terraform.io/oddparts/unifi"

// line is one controller release the tests run against.
type line struct {
	image string
	opts  testkit.Options
}

var lines = map[string]line{
	// The standalone controller: classic login, and the only one with a simple view-only account.
	"10": {
		// renovate: datasource=docker
		image: "ghcr.io/oddparts/unifi-network:10.6.111-sim@sha256:6aa8dacc2ee2c95a3873cd1fed19c36292ba9ee1a15316e6300832e1fbdbba1f",
		opts: testkit.Options{
			// The demo fleet never informs, and its gateway would take the site's only slot.
			Env: map[string]string{"UNIFI_STDOUT": "true", "TZ": "Etc/UTC", "DEMO_NUM_UAP": "0", "DEMO_NUM_UGW": "0", "DEMO_NUM_USW": "0"},
		},
	},
	// Network 11 runs only on UniFi OS: API key.
	"11": {
		// renovate: datasource=docker
		image: "ghcr.io/oddparts/unifi-os-server:11.1.69-uos6.0.24-seeded@sha256:2c9d649b0f7567b78502a6fd862f19c80c66aaf8b70cbbd958b17f71232b9822",
		opts: testkit.Options{
			Env: map[string]string{"container": "docker"},
		},
	},
}

var (
	lineName        string
	controllers     *testkit.Shared
	ubitofuBin      string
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
	// UNIFI_LIVE_IMAGE is an image to test instead, such as an early release built locally.
	l.opts.Image = envOr("UNIFI_LIVE_IMAGE", l.image)
	var err error
	pinnedVersion, err = pinnedProviderVersion("../go.mod")
	if err != nil {
		return 0, err
	}
	providerVersion = pinnedVersion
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

	if artifactRoot, err = filepath.Abs(envOr("UNIFI_LIVE_ARTIFACTS", "artifacts")); err != nil {
		return 0, err
	}
	tmp, err := os.MkdirTemp("", "ubitofu-live-")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	ubitofuBin = filepath.Join(tmp, "ubitofu")
	root, err := filepath.Abs("..")
	if err != nil {
		return 0, err
	}
	if err := goBuild(tmp, root, "-o", ubitofuBin, "./cmd/ubitofu"); err != nil {
		return 0, fmt.Errorf("build ubitofu: %w", err)
	}
	if err := setupProvider(tmp); err != nil {
		return 0, err
	}
	return m.Run(), nil
}

func pinnedProviderVersion(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "oddparts.dev/terraform-provider-unifi" {
			return strings.TrimPrefix(fields[1], "v"), nil
		}
	}
	return "", errors.New("go.mod has no oddparts.dev/terraform-provider-unifi requirement")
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
