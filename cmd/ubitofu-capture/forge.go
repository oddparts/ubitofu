// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// forge is the pull request API that GitHub and Forgejo share.
type forge struct {
	api, repo, token string
	forgejo          bool
	retryAfter       time.Duration
}

func newForge(o options) (forge, error) {
	if o.apiURL == "" || o.repository == "" || o.token == "" {
		return forge{}, fmt.Errorf("GITHUB_API_URL, GITHUB_REPOSITORY and UBITOFU_TOKEN must be set")
	}
	return forge{
		api: strings.TrimSuffix(o.apiURL, "/"), repo: o.repository, token: o.token,
		// Forgejo's API is at /api/v1; GitHub's and GitHub Enterprise's are not.
		forgejo:    strings.HasSuffix(strings.TrimSuffix(o.apiURL, "/"), "/api/v1"),
		retryAfter: o.retryAfter,
	}, nil
}

type pull struct {
	Number int    `json:"number"`
	URL    string `json:"html_url"`
	Head   struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (f forge) do(ctx context.Context, method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, f.api+"/repos/"+f.repo+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if f.forgejo {
		req.Header.Set("Authorization", "token "+f.token)
	} else {
		req.Header.Set("Authorization", "Bearer "+f.token)
	}
	client := http.Client{Timeout: time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		return resp.StatusCode, fmt.Errorf("%s %s: HTTP %d: %.300s", method, path, resp.StatusCode, data)
	}
	if out != nil {
		err = json.Unmarshal(data, out)
	}
	return resp.StatusCode, err
}

// open finds the open pull request from a branch of this repository into base.
// Forgejo cannot filter by head, so the listing is filtered here.
func (f forge) open(ctx context.Context, branch, base string) (*pull, error) {
	for page := 1; ; page++ {
		var pulls []pull
		if _, err := f.do(ctx, http.MethodGet, fmt.Sprintf("/pulls?state=open&limit=50&per_page=50&page=%d", page), nil, &pulls); err != nil {
			return nil, err
		}
		for _, p := range pulls {
			if p.Head.Ref == branch && p.Base.Ref == base && strings.EqualFold(p.Head.Repo.FullName, f.repo) {
				return &p, nil
			}
		}
		if len(pulls) == 0 {
			return nil, nil
		}
	}
}

// propose opens the pull request for branch, or brings the open one up to date.
func (f forge) propose(ctx context.Context, branch, base, title, body string) (*pull, error) {
	p, err := f.open(ctx, branch, base)
	if err != nil {
		return nil, err
	}
	text := map[string]string{"title": title, "body": body}
	if p != nil {
		_, err = f.do(ctx, http.MethodPatch, fmt.Sprintf("/pulls/%d", p.Number), text, nil)
		return p, err
	}
	text["head"], text["base"] = branch, base
	p = &pull{}
	_, err = f.do(ctx, http.MethodPost, "/pulls", text, p)
	return p, err
}

func (f forge) close(ctx context.Context, branch, base string) error {
	p, err := f.open(ctx, branch, base)
	if err != nil || p == nil {
		return err
	}
	_, err = f.do(ctx, http.MethodPatch, fmt.Sprintf("/pulls/%d", p.Number), map[string]string{"state": "closed"}, nil)
	return err
}

// errNotYet is the answer to a merge while required checks have not passed.
var errNotYet = errors.New("the forge does not allow it")

// errBaseMoved is that the base branch got a commit the capture was not checked with.
var errBaseMoved = errors.New("the base branch has moved")

// statuses returns the newest state of each commit status of sha, by name.
func (f forge) statuses(ctx context.Context, sha string) (map[string]string, error) {
	states, newest := map[string]string{}, map[string]int64{}
	for page := 1; ; page++ {
		var list []struct {
			ID      int64  `json:"id"`
			Context string `json:"context"`
			State   string `json:"state"`  // GitHub
			Status  string `json:"status"` // Forgejo
		}
		if _, err := f.do(ctx, http.MethodGet, fmt.Sprintf("/commits/%s/statuses?limit=50&per_page=50&page=%d", sha, page), nil, &list); err != nil {
			return nil, err
		}
		for _, s := range list {
			if s.ID >= newest[s.Context] {
				newest[s.Context], states[s.Context] = s.ID, cmp.Or(s.State, s.Status)
			}
		}
		if len(list) == 0 {
			return states, nil
		}
		if page == 100 {
			return nil, fmt.Errorf("commit %s has too many statuses", sha)
		}
	}
}

// merge merges the pull request, only while its head is still sha. No forge takes
// the base's commit too, so check looks at it before each try.
func (f forge) merge(ctx context.Context, number int, how, sha string, check func() error) error {
	method, path := http.MethodPut, fmt.Sprintf("/pulls/%d/merge", number)
	body := map[string]string{"merge_method": how, "sha": sha}
	if f.forgejo {
		method, body = http.MethodPost, map[string]string{"Do": how, "head_commit_id": sha}
	}
	for try := 1; ; try++ {
		if err := check(); err != nil {
			return err
		}
		status, err := f.do(ctx, method, path, body, nil)
		// Both forges answer 405 until they have worked out that a new pull request can merge.
		if status != http.StatusMethodNotAllowed {
			return err
		}
		if try == 5 {
			return fmt.Errorf("%w: %w", errNotYet, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(f.retryAfter):
		}
	}
}
