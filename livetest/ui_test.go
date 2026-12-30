// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"slices"
	"strings"
	"testing"
	"time"

	"oddparts.dev/unifi-containers/testkit"
)

// object is a controller record.
type object = map[string]any

// UI changes a site as the web UI does, apart from the code under test.
type UI struct {
	base, site, key, csrf string
	http                  *http.Client
}

var insecure = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // throwaway controller

func connect(ctx context.Context, c *testkit.Controller) (*UI, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	u := &UI{base: c.BaseURL, site: c.Site, key: c.APIKey, http: &http.Client{Jar: jar, Transport: insecure, Timeout: time.Minute}}
	if u.key != "" {
		return u, nil
	}
	at, path := u.base, "api/login"
	if c.RootURL != "" { // a UniFi OS console logs in outside the Network app
		at, path = c.RootURL, "api/auth/login"
	}
	login := &UI{base: at, http: u.http}
	status, raw, err := login.send(ctx, http.MethodPost, path, object{"username": c.Username, "password": c.Password})
	u.csrf = login.csrf
	if err != nil || !isOK(status) {
		return nil, fmt.Errorf("login: HTTP %d: %.300s %w", status, raw, err)
	}
	return u, nil
}

func newUI(t *testing.T, c *testkit.Controller) *UI {
	t.Helper()
	u, err := connect(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func (u *UI) send(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var in io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		in = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.base+"/"+path, in)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if u.key != "" {
		req.Header.Set("X-Api-Key", u.key)
	}
	if u.csrf != "" {
		req.Header.Set("X-Csrf-Token", u.csrf)
	}
	resp, err := u.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if token := resp.Header.Get("X-Csrf-Token"); token != "" {
		u.csrf = token
	}
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

// path spells a collection: "rest/...", "stat/..." and "cmd/..." are the
// classic API, "v2/..." the newer one.
func (u *UI) path(collection string) string {
	if rest, ok := strings.CutPrefix(collection, "v2/"); ok {
		return "v2/api/site/" + u.site + "/" + rest
	}
	return "api/s/" + u.site + "/" + collection
}

// call sends one request that must succeed and returns the records it answers.
func (u *UI) call(t *testing.T, method, collection string, body any) []object {
	t.Helper()
	path := u.path(collection)
	status, raw, err := u.send(t.Context(), method, path, body)
	if err != nil || !isOK(status) {
		t.Fatalf("%s %s: HTTP %d: %.600s %v", method, path, status, scrub(string(raw)), err)
	}
	if strings.HasPrefix(collection, "v2/") {
		return decodeV2(t, method, path, raw)
	}
	var envelope struct {
		Meta struct {
			RC  string `json:"rc"`
			Msg string `json:"msg"`
		} `json:"meta"`
		Data []object `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.Meta.RC != "ok" {
		t.Fatalf("%s %s: HTTP %d: %.600s", method, path, status, scrub(string(raw)))
	}
	return envelope.Data
}

func decodeV2(t *testing.T, method, path string, raw []byte) []object {
	t.Helper()
	var answer any
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &answer); err != nil {
			t.Fatalf("%s %s: not JSON: %.600s", method, path, scrub(string(raw)))
		}
	}
	var out []object
	switch v := answer.(type) {
	case []any:
		for _, e := range v {
			if o, ok := e.(object); ok {
				out = append(out, o)
			}
		}
	case object:
		out = []object{v}
	}
	return out
}

func (u *UI) create(t *testing.T, collection string, body object) object {
	t.Helper()
	got := u.call(t, http.MethodPost, collection, body)
	if len(got) == 0 || idOf(got[0]) == "" {
		t.Fatalf("create in %s answered no object: %s", collection, scrub(fmt.Sprint(got)))
	}
	return got[0]
}

func (u *UI) get(t *testing.T, collection, id string) object {
	t.Helper()
	for _, o := range u.call(t, http.MethodGet, collection, nil) {
		if idOf(o) == id {
			return o
		}
	}
	t.Fatalf("%s holds no %s", collection, id)
	return nil
}

// edit saves the whole object with patch applied, as the UI does.
func (u *UI) edit(t *testing.T, collection, id string, patch object) {
	t.Helper()
	o := u.get(t, collection, id)
	for k, v := range patch {
		o[k] = v
	}
	if collection == zones.collection {
		// UniFi refuses a zone sent back with the read-only fields it listed.
		maps.DeleteFunc(o, func(k string, _ any) bool { return !slices.Contains([]string{"_id", "name", "network_ids"}, k) })
	}
	u.call(t, http.MethodPut, collection+"/"+id, o)
}

func (u *UI) remove(t *testing.T, collection, id string) {
	t.Helper()
	u.call(t, http.MethodDelete, collection+"/"+id, nil)
}

func idOf(o object) string {
	for _, k := range []string{"_id", "id"} {
		if s, _ := o[k].(string); s != "" {
			return s
		}
	}
	return ""
}

// sites gives each test a site of its own on the shared controller.
type sites struct{ ui *UI }

func (s *sites) CreateSite(ctx context.Context, c *testkit.Controller, desc string) (string, func(context.Context) error, error) {
	mask(c.APIKey)
	if s.ui == nil {
		u, err := connect(ctx, c)
		if err != nil {
			return "", nil, err
		}
		s.ui = u
	}
	manage := func(ctx context.Context, body object) ([]object, error) {
		status, raw, err := s.ui.send(ctx, http.MethodPost, "api/s/default/cmd/sitemgr", body)
		var envelope struct {
			Data []object `json:"data"`
		}
		if err == nil && isOK(status) {
			err = json.Unmarshal(raw, &envelope)
		}
		if err != nil || !isOK(status) {
			return nil, fmt.Errorf("%v: HTTP %d: %.300s %w", body["cmd"], status, raw, err)
		}
		return envelope.Data, nil
	}
	data, err := manage(ctx, object{"cmd": "add-site", "desc": desc})
	if err != nil || len(data) == 0 {
		return "", nil, fmt.Errorf("add-site %s: %v %w", desc, data, err)
	}
	name, _ := data[0]["name"].(string)
	id := idOf(data[0])
	// A new site on UniFi OS refuses the key for some seconds.
	for deadline := time.Now().Add(time.Minute); ; {
		status, _, err := s.ui.send(ctx, http.MethodGet, "api/s/"+name+"/stat/sysinfo", nil)
		if err == nil && isOK(status) {
			break
		}
		if time.Now().After(deadline) {
			return "", nil, fmt.Errorf("new site %s still answers HTTP %d: %v", name, status, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	return name, func(ctx context.Context) error {
		_, err := manage(ctx, object{"cmd": "delete-site", "site": id})
		return err
	}, nil
}
