// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// The module init writes is one OpenTofu accepts, and doctor passes on it until
// the credential is wrong.
func TestInitAndDoctor(t *testing.T) {
	c := controllers.Controller(t)
	s := newSandbox(t, c)
	s.Dir = filepath.Join(t.TempDir(), "module")

	args := []string{"init", "--dir", s.Dir, "--url", s.Ubitofu.URL, "--site", c.Site, "--insecure"}
	credential := "LIVE_API_KEY"
	if c.APIKey != "" {
		args = append(args, "--api-key-ref", credential)
	} else {
		credential = "LIVE_PASSWORD"
		args = append(args, "--username", c.Username, "--password-ref", credential)
	}
	// The sandbox's directory does not exist yet, so run from another.
	module := s.Dir
	s.Dir = t.TempDir()
	if out, errOut, code := s.command(ubitofuBin, args...); code != 0 {
		t.Fatalf("init exited %d:\n%s%s", code, out, errOut)
	}
	s.Dir = module
	// init pins the tested release; a build of the provider has another version.
	s.codeEdit(fmt.Sprintf("version = %q", pinnedVersion), fmt.Sprintf("version = %q", providerVersion))
	s.tofu("init", "-input=false", "-no-color")
	s.tofu("validate", "-no-color")

	doctor := func() (string, int) {
		n := len(s.Ubitofu.Requests(0))
		out, errOut, code := s.command(ubitofuBin, "doctor")
		s.artifact("doctor.log", string(out)+string(errOut))
		if w := writes(s.Ubitofu.Requests(n)); len(w) > 0 {
			t.Errorf("doctor sent more than reads: %v", w)
		}
		for _, secret := range []string{c.APIKey, c.Password} {
			if secret != "" && strings.Contains(string(out)+string(errOut), secret) {
				t.Fatal("doctor printed the credential")
			}
		}
		return string(out), code
	}
	if out, code := doctor(); code != 0 {
		t.Errorf("doctor exited %d:\n%s", code, scrub(out))
	}

	s.setenv(credential, "livetest-wrong-credential")
	if out, code := doctor(); code != 1 || !strings.Contains(out, "FAIL  login: ") {
		t.Errorf("doctor with a wrong credential exited %d:\n%s", code, scrub(out))
	}
}
