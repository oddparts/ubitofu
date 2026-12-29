// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Checkouts to build instead of the released provider and the pinned SDK.
var (
	providerDir = os.Getenv("UNIFI_LIVE_PROVIDER_DIR")
	sdkDir      = os.Getenv("UNIFI_LIVE_SDK_DIR")
)

func run(dir string, env []string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s in %s: %w\n%s", name, strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

// goBuild builds packages of the module at dir, against the SDK checkout if there is one.
func goBuild(tmp, dir string, args ...string) error {
	env := []string{"CGO_ENABLED=0"}
	if sdkDir != "" {
		work, err := os.MkdirTemp(tmp, "work-")
		if err != nil {
			return err
		}
		if _, err := run(work, []string{"GOWORK="}, "go", "work", "init", dir, sdkDir); err != nil {
			return err
		}
		env = append(env, "GOWORK="+filepath.Join(work, "go.work"))
	}
	_, err := run(dir, env, "go", append([]string{"build", "-buildvcs=true"}, args...)...)
	return err
}

// build is what a binary says it was made from.
type build struct{ commit, sdk string }

func readBuild(path string) (build, error) {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return build{}, err
	}
	var b build
	modified := false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			b.commit = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	if modified {
		b.commit += ".modified"
	}
	for _, d := range info.Deps {
		if d.Replace != nil {
			d = d.Replace
		}
		// Released providers have it under an older path.
		if strings.HasSuffix(d.Path, "/go-unifi") {
			b.sdk = d.Version
		}
	}
	return b, nil
}

// checkSDK fails if the binary at path was not built from the SDK checkout.
func (b build) checkSDK(path string) error {
	if sdkDir != "" && b.sdk != "(devel)" {
		return fmt.Errorf("%s was built with go-unifi %q, not the checkout in %s", path, b.sdk, sdkDir)
	}
	return nil
}

// buildProvider puts a provider built from providerDir in the mirror and sets providerVersion.
func buildProvider(tmp, mirror string) error {
	bin := filepath.Join(tmp, "terraform-provider-unifi")
	if err := goBuild(tmp, providerDir, "-trimpath", "-o", bin, "."); err != nil {
		return fmt.Errorf("build the provider: %w", err)
	}
	b, err := readBuild(bin)
	if err != nil {
		return err
	}
	if b.commit == "" {
		return fmt.Errorf("the provider built from %s does not say its commit", providerDir)
	}
	// Above every release, as doctor wants the tested release or later, and never one itself.
	commit, modified, _ := strings.Cut(b.commit, ".")
	providerVersion = "999.0.0-g" + commit[:12]
	if modified != "" {
		providerVersion += "." + modified
	}
	dir := filepath.Join(mirror, providerSource, providerVersion, runtime.GOOS+"_"+runtime.GOARCH)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Rename(bin, filepath.Join(dir, "terraform-provider-unifi_v"+providerVersion)); err != nil {
		return err
	}
	providerSum, err = installedSum(mirror)
	return err
}

// installedProvider is the one provider binary under root, a mirror or .terraform/providers.
func installedProvider(root string) (string, error) {
	pattern := filepath.Join(root, providerSource, providerVersion, runtime.GOOS+"_"+runtime.GOARCH, "terraform-provider-unifi*")
	found, err := filepath.Glob(pattern)
	if err != nil {
		return "", err
	}
	if len(found) != 1 {
		return "", fmt.Errorf("%d files match %s, want 1", len(found), pattern)
	}
	return found[0], nil
}

func installedSum(root string) (string, error) {
	path, err := installedProvider(root)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	return fmt.Sprintf("%x", sha256.Sum256(data)), err
}

// checkProvider fails unless the module at dir installed the provider under test.
func checkProvider(dir string) error {
	sum, err := installedSum(filepath.Join(dir, ".terraform", "providers"))
	if err == nil && sum != providerSum {
		err = fmt.Errorf("%s installed a provider with digest %s, want %s", dir, sum, providerSum)
	}
	return err
}

// setupProvider makes the one mirror every tofu installs the provider from, so
// that no test depends on the registry.
func setupProvider(tmp string) error {
	seed, mirror := filepath.Join(tmp, "seed"), filepath.Join(tmp, "mirror")
	if err := os.MkdirAll(seed, 0o700); err != nil {
		return err
	}
	if providerDir != "" {
		if err := buildProvider(tmp, mirror); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(seed, "main.tf"), []byte(requirements()), 0o600); err != nil {
		return err
	}
	if providerDir == "" {
		if _, err := run(seed, nil, "tofu", "providers", "mirror", mirror); err != nil {
			return err
		}
	}
	rc := filepath.Join(tmp, "tofu.rc")
	config := fmt.Sprintf("provider_installation {\n  filesystem_mirror {\n    path    = %q\n    include = [%q]\n  }\n}\n",
		mirror, providerSource)
	if err := os.WriteFile(rc, []byte(config), 0o600); err != nil {
		return err
	}
	tofuEnv = []string{"TF_CLI_CONFIG_FILE=" + rc, "TF_IN_AUTOMATION=1"}
	if _, err := run(seed, tofuEnv, "tofu", "init", "-input=false", "-no-color"); err != nil {
		return err
	}
	if providerDir == "" {
		var err error
		if providerSum, err = installedSum(filepath.Join(seed, ".terraform", "providers")); err != nil {
			return err
		}
	}
	if err := checkProvider(seed); err != nil {
		return err
	}
	return logBuilds(filepath.Join(seed, ".terraform", "providers"))
}

// logBuilds prints the commit of each project the tests run.
func logBuilds(installed string) error {
	sdk := ""
	if sdkDir != "" {
		commit, err := run(sdkDir, nil, "git", "describe", "--always", "--dirty=.modified", "--abbrev=40", "--exclude=*")
		if err != nil {
			return err
		}
		sdk = " checkout " + commit
	}
	provider, err := installedProvider(installed)
	if err != nil {
		return err
	}
	for _, bin := range []struct{ name, path string }{{"ubitofu", ubitofuBin}, {"provider " + providerVersion, provider}} {
		b, err := readBuild(bin.path)
		if err == nil {
			err = b.checkSDK(bin.path)
		}
		if err != nil {
			return err
		}
		fmt.Printf("livetest: %s: commit %s, go-unifi %s%s\n", bin.name, b.commit, b.sdk, sdk)
	}
	return nil
}

// checkoutDirs makes the paths absolute: the builds run in other directories.
func checkoutDirs() error {
	if sdkDir != "" && providerDir == "" {
		return errors.New("UNIFI_LIVE_SDK_DIR needs UNIFI_LIVE_PROVIDER_DIR: a released provider has its SDK built in")
	}
	for _, dir := range []*string{&providerDir, &sdkDir} {
		if *dir == "" {
			continue
		}
		abs, err := filepath.Abs(*dir)
		if err != nil {
			return err
		}
		*dir = abs
	}
	return nil
}
