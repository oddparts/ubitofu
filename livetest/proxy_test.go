// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Proxy stands in front of the controller, records every request and can
// rewrite what a collection answers.
type Proxy struct {
	URL string

	mu       sync.Mutex
	requests []string // "GET /path"
	rewrite  map[string]func([]byte) []byte
}

func newProxy(t *testing.T, target string) *Proxy {
	t.Helper()
	to, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{rewrite: map[string]func([]byte) []byte{}}
	forward := &httputil.ReverseProxy{
		Transport: insecure,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(to)
			r.Out.Header.Del("Accept-Encoding") // bodies must arrive readable
		},
		ModifyResponse: p.modify,
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.requests = append(p.requests, r.Method+" "+r.URL.Path)
		p.mu.Unlock()
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	p.URL = server.URL
	return p
}

// Rewrite changes the answer of every GET whose path ends in suffix.
func (p *Proxy) Rewrite(suffix string, f func([]byte) []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rewrite[suffix] = f
}

func (p *Proxy) modify(resp *http.Response) error {
	p.mu.Lock()
	var f func([]byte) []byte
	for suffix, g := range p.rewrite {
		if resp.Request.Method == http.MethodGet && strings.HasSuffix(resp.Request.URL.Path, suffix) {
			f = g
		}
	}
	p.mu.Unlock()
	if f == nil {
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	body = f(body)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

// Requests are those made since the first n.
func (p *Proxy) Requests(n int) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.requests[n:])
}

// writes are the requests that could change the controller: all but GET and login.
func writes(requests []string) []string {
	var out []string
	for _, r := range requests {
		method, path, _ := strings.Cut(r, " ")
		login := method == http.MethodPost && (strings.HasSuffix(path, "/api/login") || strings.HasSuffix(path, "/api/auth/login"))
		if method != http.MethodGet && !login {
			out = append(out, r)
		}
	}
	return out
}
