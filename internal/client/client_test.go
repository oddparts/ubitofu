// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package client

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/go-unifi/unifi"
	"oddparts.dev/ubitofu/internal/config"
	"oddparts.dev/ubitofu/internal/controller"
)

const (
	key  = "synthetic-api-key"
	list = "api/s/default/rest/tag"
)

// controllerFake answers list to a holder of key, and 404 to anything else.
func controllerFake(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Header.Get("X-Api-Key") != key:
		w.WriteHeader(http.StatusUnauthorized)
	case r.URL.Path == "/proxy/network/"+list:
		_, _ = io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func serve(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func settings(url string) *config.Config {
	return &config.Config{ControllerURL: url, Dialect: "unifi-os", VerifyTLS: true, APIKeySource: "env", APIKey: key}
}

// get connects as cfg says and lists path, keeping the client's 404 test.
func get(ctx context.Context, cfg *config.Config, path string) (body string, is404 bool, err error) {
	api, notFound, err := New(ctx, cfg)
	if err != nil {
		return "", false, err
	}
	var raw json.RawMessage
	err = api.Do(ctx, http.MethodGet, path, nil, &raw)
	return string(raw), err != nil && notFound(err), err
}

func TestRead(t *testing.T) {
	srv := serve(t, controllerFake)
	body, _, err := get(t.Context(), settings(srv.URL), list)
	if err != nil || !strings.Contains(body, `"rc":"ok"`) {
		t.Fatal(body, err)
	}
	if _, is404, err := get(t.Context(), settings(srv.URL), "api/s/default/rest/none"); !is404 {
		t.Error("404:", err)
	}
	cfg := settings(srv.URL)
	cfg.APIKey = "synthetic-revoked-key"
	_, is404, err := get(t.Context(), cfg, list)
	var rejected *unifi.LoginRequiredError
	if is404 || !errors.As(err, &rejected) || strings.Contains(err.Error(), "revoked-key") {
		t.Error("401:", is404, err)
	}
}

// The SDK gives a 5xx no type, so this holds its wording to what New looks for.
func TestServerError(t *testing.T) {
	for status, want := range map[int]string{503: "503 Service Unavailable", 501: "501 Not Implemented", 403: "", 401: ""} {
		srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, list) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, "<html>500 giving up</html>")
		})
		_, _, err := get(t.Context(), settings(srv.URL), list)
		var failed *controller.ServerError
		if errors.As(err, &failed) != (want != "") || failed != nil && failed.Status != want {
			t.Errorf("%d: %v", status, err)
		}
	}
}

func TestOnlyGET(t *testing.T) {
	var writes atomic.Int32
	srv := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
	})
	api, _, err := New(t.Context(), settings(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, ""} {
		if err := api.Do(t.Context(), method, list, map[string]string{}, nil); err == nil {
			t.Errorf("%q was sent", method)
		}
	}
	if writes.Load() != 0 {
		t.Error("writes:", writes.Load())
	}
}

func TestRedirectToAnotherHost(t *testing.T) {
	var hits atomic.Int32
	other := serve(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	away := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, away+r.URL.Path, http.StatusFound)
	})
	_, _, err := get(t.Context(), settings(srv.URL), list)
	if err == nil || !strings.Contains(err.Error(), "redirect") || hits.Load() != 0 {
		t.Error(hits.Load(), err)
	}
}

func TestTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(controllerFake))
	t.Cleanup(srv.Close)
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(bundle, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		set  func(*config.Config)
		want string
	}{
		"untrusted":  {func(*config.Config) {}, "certificate"},
		"ca bundle":  {func(c *config.Config) { c.CABundle = bundle }, ""},
		"unverified": {func(c *config.Config) { c.VerifyTLS = false }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := settings(srv.URL)
			tt.set(cfg)
			_, _, err := get(t.Context(), cfg, list)
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Error(err)
			}
		})
	}
}

func TestHang(t *testing.T) {
	srv := serve(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, _, err := get(ctx, settings(srv.URL), list); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
}

// fakeOp puts a shell script on PATH as the only op.
func fakeOp(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "op"), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
}

func opSettings(url string) *config.Config {
	cfg := settings(url)
	cfg.APIKeySource, cfg.APIKeyRef, cfg.APIKey = "op", "op://vault/item/field", ""
	return cfg
}

func TestOpKey(t *testing.T) {
	srv := serve(t, controllerFake)
	fakeOp(t, `[ "$*" = "read op://vault/item/field" ] && echo `+key+"\n")
	cfg := opSettings(srv.URL)
	if _, _, err := get(t.Context(), cfg, list); err != nil {
		t.Fatal(err)
	}
	// The run redacts what cfg holds.
	if string(cfg.APIKey) != key {
		t.Error("cfg does not hold the key")
	}
}

func TestOpFails(t *testing.T) {
	for name, tt := range map[string]struct{ script, want string }{
		"refused": {"echo printed-secret; echo \"$2 printed-secret\" >&2; exit 1\n", "exit status 1"},
		"empty":   {"echo\n", "returned nothing"},
		"hang":    {"sleep 10\n", "deadline exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			fakeOp(t, tt.script)
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, _, err := New(ctx, opSettings("http://127.0.0.1:1"))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatal(err)
			}
			if strings.Contains(err.Error(), "printed-secret") || strings.Contains(err.Error(), "op://") {
				t.Error("leaks:", err)
			}
			if time.Since(start) > 5*time.Second {
				t.Error("op outlived the context")
			}
		})
	}
	t.Run("missing", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		_, _, err := New(t.Context(), opSettings("http://127.0.0.1:1"))
		if err == nil || !strings.Contains(err.Error(), "1Password is unavailable") {
			t.Error(err)
		}
	})
}

// The classic dialect logs in with a password, which is the SDK's one POST.
func TestPasswordLogin(t *testing.T) {
	const password = "synthetic-password"
	var refuse atomic.Bool
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			http.Redirect(w, r, "/manage", http.StatusFound)
		case "/api/login":
			body, _ := io.ReadAll(r.Body)
			if refuse.Load() || !strings.Contains(string(body), password) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"meta":{"rc":"error","msg":"bad `+password+`"}}`)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "unifises", Value: "s", Path: "/"})
		case "/" + list:
			_, _ = io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	fakeOp(t, "echo "+password+"\n")
	cfg := &config.Config{
		ControllerURL: srv.URL, Dialect: "classic", VerifyTLS: true,
		Username: "reader", PasswordSource: "op", PasswordRef: "op://vault/item/field",
	}
	if _, _, err := get(t.Context(), cfg, list); err != nil {
		t.Fatal(err)
	}
	refuse.Store(true)
	_, _, err := get(t.Context(), cfg, list)
	if err == nil || !strings.Contains(err.Error(), "bad [redacted]") {
		t.Error(err)
	}
}
