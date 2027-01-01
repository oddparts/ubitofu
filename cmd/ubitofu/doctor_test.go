// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"oddparts.dev/ubitofu/internal/coverage"
)

const doctorKey = "synthetic-doctor-key"

// healthy answers as a controller with one site and nothing on it. It refuses
// any method but GET.
func healthy(w http.ResponseWriter, r *http.Request) {
	switch path := r.URL.Path; {
	case r.Method != http.MethodGet:
		w.WriteHeader(http.StatusMethodNotAllowed)
	case strings.HasSuffix(path, "api/self/sites"):
		_, _ = io.WriteString(w, `{"meta":{"rc":"ok"},"data":[{"_id":"s1","name":"default","desc":"Default"}]}`)
	case strings.HasSuffix(path, "global/config/network"):
		_, _ = io.WriteString(w, `{"mdns":true}`)
	case strings.HasPrefix(path, "/proxy/network/v2/"):
		_, _ = io.WriteString(w, `[]`)
	case strings.HasPrefix(path, "/proxy/network/api/"):
		_, _ = io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// answering is healthy, except that a path with this ending gets the status.
func answering(ending string, status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, ending) {
			healthy(w, r)
			return
		}
		w.Header().Set("Retry-After", "0") // the client retries a 503
		w.WriteHeader(status)
		// An echo of the key, which must not reach the output.
		_, _ = io.WriteString(w, `{"meta":{"rc":"error","msg":"no `+r.Header.Get("X-Api-Key")+`"}}`)
	}
}

func lockFile(source, version string) string {
	return "provider " + strconv.Quote(source) + " {\n  version = " + strconv.Quote(version) + "\n}\n"
}

func TestDoctor(t *testing.T) {
	goodProvider := "provider \"unifi\" {\n  api_url = \"http://unused\"\n}\n"
	goodLock := lockFile(providerSource, coverage.ProviderVersion)
	for _, tt := range []struct {
		name    string
		handler http.HandlerFunc
		tls     bool
		url     string // instead of the server's
		config  string // added to ubitofu.toml
		args    []string
		env     []string
		tofu    string // the version the fake reports; "-" for no tofu
		tofuBin string // binary name to create in bin; defaults to "tofu"
		files   map[string]string
		code    int
		fails   []string // the checks that failed
		want    string
		skips   int
	}{
		{name: "healthy"},
		{
			name: "custom tofu binary from config", config: `tofu_binary = "terraform"`, tofuBin: "terraform",
		},
		{
			name: "tofu binary flag overrides config", config: `tofu_binary = "missing-bin"`,
			args: []string{"--tofu-binary", "terraform"}, tofuBin: "terraform",
		},
		{
			name: "provider settings from tf.json",
			files: map[string]string{
				"providers.tf":      "",
				"providers.tf.json": `{"provider":{"unifi":{"api_url":"http://unused"}}}`,
			},
		},
		{
			name: "tofu shadows tf for provider settings",
			files: map[string]string{
				"providers.tf":   "provider \"unifi\" {}\n",
				"providers.tofu": goodProvider,
			},
		},
		{
			name: "broken module fails provider settings",
			files: map[string]string{
				"broken.tf.json": `{"resource":{"z":"bad"}}`,
			},
			code: 1, fails: []string{"provider settings"}, want: "broken.tf.json:1:",
		},
		{
			name: "no config", config: "nonsense", code: 2, fails: []string{"config"}, want: `did you mean`, skips: 6,
		},
		{
			name: "unset variable", env: []string{"DOCTOR_KEY="}, code: 2, fails: []string{"config"},
			want: "fix: export that variable", skips: 6,
		},
		{name: "no tofu", tofu: "-", code: 1, fails: []string{"tofu"}, want: "install OpenTofu"},
		{name: "old tofu", tofu: "1.11.9", code: 1, fails: []string{"tofu"}, want: "1.11.9 is older"},
		{
			name: "workdir not writable", config: `workdir = "/proc"`, code: 1,
			fails: []string{"working directory", "provider version", "provider settings"}, want: "write access to /proc",
		},
		{
			name: "no workdir", config: `workdir = "missing"`, code: 1,
			fails: []string{"working directory"}, want: "missing is not a directory", skips: 2,
		},
		{
			name: "not initialised", files: map[string]string{".terraform.lock.hcl": ""}, code: 1,
			fails: []string{"provider version"}, want: "fix: run tofu init",
		},
		{name: "not installed", env: []string{"TF_DATA_DIR=elsewhere"}, code: 1, fails: []string{"provider version"}, want: "not installed"},
		{
			name: "old provider", files: map[string]string{".terraform.lock.hcl": lockFile(providerSource, "0.114.0")},
			code: 1, fails: []string{"provider version"}, want: `has oddparts/unifi "0.114.0"`,
		},
		{
			name: "other provider", code: 1, fails: []string{"provider version"}, want: "ubiquiti-community",
			files: map[string]string{".terraform.lock.hcl": lockFile("registry.opentofu.org/ubiquiti-community/unifi", "0.41.0")},
		},
		{
			name: "no URL for tofu", files: map[string]string{"providers.tf": "provider \"unifi\" {}\n"}, code: 1,
			fails: []string{"provider settings"}, want: "no controller URL",
		},
		{
			name: "no credential for tofu", env: []string{"UNIFI_API_KEY="}, code: 1,
			fails: []string{"provider settings"}, want: "fix: export UNIFI_API_KEY",
		},
		{
			name: "provider verifies TLS", tls: true, config: "verify_tls = false", code: 1,
			fails: []string{"provider settings"}, want: "allow_insecure = true",
		},
		{
			name: "unreachable", url: "http://127.0.0.1:1", code: 1, fails: []string{"controller"},
			want: "check controller_url", skips: 2,
		},
		{name: "untrusted certificate", tls: true, code: 1, fails: []string{"controller"}, want: "set ca_bundle", skips: 2},
		{
			name: "key refused", handler: answering("api/self/sites", 401), code: 1, fails: []string{"login"},
			want: "API key rejected", skips: 1,
		},
		{
			name: "wrong site", config: "site_is_other", code: 1, fails: []string{"login"},
			want: `no site "other"; it sees default`, skips: 1,
		},
		{
			name: "cannot read", handler: answering("rest/wlanconf", 403), code: 1, fails: []string{"read access"},
			want: "rest/wlanconf",
		},
		{
			name: "one type fails", handler: answering("firewall-policies", 503), code: 1, fails: []string{"read access"},
			want: "unifi_firewall_policy (GET v2/api/site/default/firewall-policies: the controller answered 503 Service Unavailable)",
		},
		{
			name: "networks fail", handler: answering("rest/networkconf", 503), code: 1, fails: []string{"read access"},
			want: "fix: look for that request in the server.log",
		},
		{
			name: "every independent check runs", tofu: "-", handler: answering("rest/wlanconf", 403),
			files: map[string]string{".terraform.lock.hcl": ""}, code: 1,
			fails: []string{"tofu", "provider version", "read access"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			handler := tt.handler
			if handler == nil {
				handler = healthy
			}
			var mu sync.Mutex
			var methods []string
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				methods = append(methods, r.Method)
				mu.Unlock()
				handler(w, r)
			}))
			if tt.tls {
				srv.StartTLS()
			} else {
				srv.Start()
			}
			defer srv.Close()

			url := tt.url
			if url == "" {
				url = srv.URL
			}
			site, extra := "default", tt.config
			switch extra {
			case "site_is_other":
				site, extra = "other", ""
			case "nonsense":
				extra = `controller_uri = "x"`
			}
			bin, module := t.TempDir(), t.TempDir()
			if tt.tofu != "-" {
				version := tt.tofu
				if version == "" {
					version = "1.12.0"
				}
				tofuBin := tt.tofuBin
				if tofuBin == "" {
					tofuBin = "tofu"
				}
				script := "#!/bin/sh\necho '{\"terraform_version\":\"" + version + "\"}'\n"
				if err := os.WriteFile(filepath.Join(bin, tofuBin), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			files := map[string]string{"providers.tf": goodProvider, ".terraform.lock.hcl": goodLock}
			maps.Copy(files, tt.files)
			if !strings.Contains(extra, "workdir") {
				extra += "\nworkdir = " + strconv.Quote(module)
			}
			files["ubitofu.toml"] = "controller_url = " + strconv.Quote(url) + "\nsite = " + strconv.Quote(site) +
				"\napi_key_source = \"env\"\napi_key_ref = \"DOCTOR_KEY\"\n" + extra + "\n"
			installed := filepath.Join(module, ".terraform", "providers", providerSource, coverage.ProviderVersion)
			if err := os.MkdirAll(installed, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, text := range files {
				if text == "" {
					if err := os.Remove(filepath.Join(module, name)); err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					continue
				}
				if err := os.WriteFile(filepath.Join(module, name), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			args := append([]string{"doctor", "--config", filepath.Join(module, "ubitofu.toml")}, tt.args...)
			cmd := command(t, "", args...)
			cmd.Env = append(cmd.Env, "PATH="+bin, "DOCTOR_KEY="+doctorKey, "UNIFI_API_KEY="+doctorKey,
				"UNIFI_API=", "UNIFI_USERNAME=", "UNIFI_PASSWORD=", "UNIFI_INSECURE=")
			cmd.Env = append(cmd.Env, tt.env...)
			out, err := cmd.CombinedOutput()
			if code := exitCode(t, err); code != tt.code {
				t.Errorf("exit %d, want %d", code, tt.code)
			}
			var failed []string
			skips := 0
			lines := strings.Split(string(out), "\n")
			for i, line := range lines {
				if rest, ok := strings.CutPrefix(line, "FAIL  "); ok {
					name, _, _ := strings.Cut(rest, ":")
					failed = append(failed, name)
					if !strings.HasPrefix(lines[i+1], "      fix: ") {
						t.Errorf("%s offers no fix", name)
					}
				}
				if strings.HasPrefix(line, "skip  ") {
					skips++
				}
			}
			if !slices.Equal(failed, tt.fails) || skips != tt.skips || !strings.Contains(string(out), tt.want) {
				t.Errorf("failed %q, want %q; %d skipped, want %d:\n%s", failed, tt.fails, skips, tt.skips, out)
			}
			if strings.Contains(string(out), doctorKey) {
				t.Errorf("the key is in the output:\n%s", out)
			}
			mu.Lock()
			defer mu.Unlock()
			if slices.ContainsFunc(methods, func(m string) bool { return m != http.MethodGet }) {
				t.Errorf("sent %q", methods)
			}
			if left, _ := filepath.Glob(filepath.Join(module, ".ubitofu*")); len(left) > 0 {
				t.Errorf("left %q behind", left)
			}
		})
	}
}
