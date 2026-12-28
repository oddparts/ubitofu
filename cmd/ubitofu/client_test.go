// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The command as built, against a controller over HTTP and a fake tofu and op.
func TestCommandAgainstController(t *testing.T) {
	const key = "synthetic-command-key"
	// listAll answers every collection with nothing in it.
	listAll := func(w http.ResponseWriter, r *http.Request) {
		switch path := r.URL.Path; {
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
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	for _, tt := range []struct {
		name    string
		handler http.HandlerFunc
		url     string // instead of the server's
		code    int
		want    string
	}{
		{name: "in sync", handler: listAll},
		{
			name: "rc error", handler: answer(200, `{"meta":{"rc":"error","msg":"api.err.No"},"data":[]}`),
			code: 1, want: "not a successful list",
		},
		{name: "key refused", handler: answer(401, ""), code: 1, want: "API key rejected"},
		{
			name: "key echoed", handler: answer(403, `{"meta":{"rc":"error","msg":"bad `+key+`"}}`),
			code: 1, want: "bad [redacted]",
		},
		{
			name: "hang", handler: func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
			code: 1, want: "deadline exceeded",
		},
		{
			name: "userinfo", handler: listAll, url: "http://admin:" + key + "@127.0.0.1:1",
			code: 1, want: "must not contain a user name or password",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var sent []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				sent = append(sent, r.Method+" "+r.Header.Get("X-Api-Key"))
				mu.Unlock()
				tt.handler(w, r)
			}))
			defer srv.Close()
			url := tt.url
			if url == "" {
				url = srv.URL
			}
			dir := t.TempDir()
			for name, text := range map[string]string{
				"tofu": "#!/bin/sh\ncase \"$1\" in\nproviders) echo '{\"format_version\":\"1.0\"}' ;;\n" +
					"show) echo '{\"format_version\":\"1.2\"}' ;;\nesac\n",
				"op": "#!/bin/sh\necho " + key + "\n",
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			module := t.TempDir()
			config := filepath.Join(dir, "controller.toml")
			if err := os.WriteFile(config, fmt.Appendf(nil,
				"controller_url = %q\nsite = \"default\"\nworkdir = %q\napi_key_source = \"op\"\napi_key_ref = \"op://v/i/f\"\n",
				url, module), 0o600); err != nil {
				t.Fatal(err)
			}
			timeout := "1m"
			if tt.name == "hang" {
				timeout = "1s"
			}
			cmd := command(t, "", "reconcile", "--config", config, "--format", "json", "--timeout", timeout)
			cmd.Env = append(cmd.Env, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if code := exitCode(t, err); code != tt.code || !strings.Contains(string(out), tt.want) {
				t.Errorf("exit %d, output %s", code, out)
			}
			if strings.Contains(string(out), key) {
				t.Errorf("the key is in the output: %s", out)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, request := range sent {
				if request != "GET "+key {
					t.Errorf("sent %q", request)
				}
			}
			if (len(sent) == 0) != (tt.url != "") {
				t.Errorf("%d requests", len(sent))
			}
			_, err = os.Stat(filepath.Join(module, "COVERAGE.md"))
			if (err == nil) != (tt.code == 0) {
				t.Error("COVERAGE.md:", err)
			}
		})
	}
}
