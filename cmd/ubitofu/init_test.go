// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oddparts.dev/ubitofu/internal/config"
)

func initIn(t *testing.T, args ...string) (int, string) {
	t.Helper()
	cmd := command(t, "", append([]string{"init"}, args...)...)
	cmd.Env = append(cmd.Env, "UNIFI_API_KEY=synthetic-init-key", "UNIFI_PASSWORD=synthetic-init-password")
	out, err := cmd.CombinedOutput()
	return exitCode(t, err), string(out)
}

func contents(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = string(data)
	}
	return out
}

func TestInit(t *testing.T) {
	for _, tt := range []struct {
		name, args, variable string
		toml, module         []string
	}{
		{
			name: "API key", args: "--url https://unifi.example", variable: "UNIFI_API_KEY",
			toml:   []string{`api_key_source  = "env"`, `api_key_ref     = "UNIFI_API_KEY"`},
			module: []string{`api_url = "https://unifi.example"`, providerSource},
		},
		{
			name:     "classic",
			args:     "--url https://unifi.example:8443 --username admin --insecure --password-ref CUSTOM_PASS",
			variable: "CUSTOM_PASS",
			toml:     []string{`dialect         = "classic"`, `password_source = "env"`, `password_ref    = "CUSTOM_PASS"`, "verify_tls      = false"},
			module:   []string{"allow_insecure = true", "# The provider reads UNIFI_USERNAME and UNIFI_PASSWORD from the environment.", "# ubitofu.toml reads CUSTOM_PASS"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "new")
			code, out := initIn(t, append(strings.Fields(tt.args), "--dir", dir)...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, out)
			}
			files := contents(t, dir)
			for name, wants := range map[string][]string{"ubitofu.toml": tt.toml, "providers.tf": tt.module} {
				for _, want := range wants {
					if !strings.Contains(files[name], want) {
						t.Errorf("%s lacks %q:\n%s", name, want, files[name])
					}
				}
			}
			for name, text := range files {
				if strings.Contains(text, "synthetic-init") {
					t.Errorf("%s holds a secret", name)
				}
			}
			// The written config is one ubitofu accepts.
			lookup := func(name string) (string, bool) { return "x", name == tt.variable }
			if _, err := config.Load(filepath.Join(dir, "ubitofu.toml"), lookup); err != nil {
				t.Error(err)
			}
			if !strings.Contains(files[".gitignore"], "*.tfstate") {
				t.Errorf(".gitignore: %q", files[".gitignore"])
			}
		})
	}
}

func TestInitRefuses(t *testing.T) {
	const pasted = "Sup3rSecretValue"
	for _, tt := range []struct {
		name, args, file, want string
	}{
		{name: "no URL", args: "", want: "--url is required"},
		{name: "password in URL", args: "--url https://a:" + pasted + "@unifi.example", want: "must not contain"},
		{name: "URL with a path", args: "--url https://unifi.example/network", want: "with no path"},
		{name: "secret as reference", args: "--url https://u.example --api-key-ref " + pasted, want: "never the secret itself"},
		{name: "op reference", args: "--url https://u.example --api-key-ref op://v/i/f", want: "never the secret itself"},
		{name: "two logins", args: "--url https://u.example --username a --api-key-ref K", want: "two ways"},
		{name: "password without user", args: "--url https://u.example --password-ref P", want: "needs --username"},
		{name: "report flag", args: "--url https://u.example --format json", want: "not defined"},
		{name: "existing file", args: "--url https://u.example", file: "providers.tf", want: "is not empty"},
		{name: "unrelated file", args: "--url https://u.example", file: "notes.md", want: "is not empty"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			before := map[string]string{}
			if tt.file != "" {
				before[tt.file] = "mine"
				if err := os.WriteFile(filepath.Join(dir, tt.file), []byte("mine"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			code, out := initIn(t, append(strings.Fields(tt.args), "--dir", dir)...)
			if code != 2 || !strings.Contains(out, tt.want) || strings.Contains(out, pasted) {
				t.Errorf("exit %d: %s", code, out)
			}
			if after := contents(t, dir); len(after) != len(before) || after[tt.file] != before[tt.file] {
				t.Errorf("the directory changed: %q", after)
			}
		})
	}
}
