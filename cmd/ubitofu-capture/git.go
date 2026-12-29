// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Who the recipe commits as; a commit by anyone else on its branches is a person's.
const botName, botEmail = "ubitofu", "ubitofu@users.noreply.invalid"

type repo struct {
	dir   string
	token string
}

func (r repo) git(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME="+botName, "GIT_AUTHOR_EMAIL="+botEmail,
		"GIT_COMMITTER_NAME="+botName, "GIT_COMMITTER_EMAIL="+botEmail)
	if r.token != "" {
		// In the environment, so the token shows in no process list or git config.
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + r.token))
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraheader",
			"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic "+basic)
	}
	cmd.Env = append(cmd.Env, env...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errOut.String()))
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

// dirty is every file that differs from HEAD, apart from what tofu and ubitofu keep for themselves.
func (r repo) dirty(ctx context.Context) ([]string, error) {
	out, err := r.git(ctx, nil, "status", "--porcelain", "-z", "--no-renames", "--untracked-files=all")
	if err != nil {
		return nil, err
	}
	var names []string
	for entry := range strings.SplitSeq(out, "\x00") {
		if len(entry) < 4 {
			continue
		}
		name := entry[3:]
		parts := strings.Split(name, "/")
		if !slices.Contains(parts, ".terraform") && !slices.Contains(parts, ".ubitofu") {
			names = append(names, name)
		}
	}
	return names, nil
}

// commit makes a commit of files on top of HEAD without moving any branch.
func (r repo) commit(ctx context.Context, files []string, message string) (string, error) {
	tmp, err := os.MkdirTemp("", "ubitofu-index-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	index := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err := r.git(ctx, index, "read-tree", "HEAD"); err != nil {
		return "", err
	}
	if _, err := r.git(ctx, index, append([]string{"add", "-A", "--"}, files...)...); err != nil {
		return "", err
	}
	tree, err := r.git(ctx, index, "write-tree")
	if err != nil {
		return "", err
	}
	return r.git(ctx, nil, "commit-tree", tree, "-p", "HEAD", "-m", message)
}

// remote is the commit a branch of origin points at, or "".
func (r repo) remote(ctx context.Context, branch string) (string, error) {
	out, err := r.git(ctx, nil, "ls-remote", "origin", "refs/heads/"+branch)
	sha, _, _ := strings.Cut(out, "\t")
	return sha, err
}

var errPersonsCommits = errors.New("the branch has a person's commits")

// botBranch returns a branch's head, and errPersonsCommits if it holds a commit
// the recipe did not make.
func (r repo) botBranch(ctx context.Context, branch string) (string, error) {
	sha, err := r.remote(ctx, branch)
	if err != nil || sha == "" {
		return "", err
	}
	if _, err := r.git(ctx, nil, "fetch", "--quiet", "origin", "refs/heads/"+branch); err != nil {
		return "", err
	}
	out, err := r.git(ctx, nil, "log", "--format=%ae%n%ce", "HEAD.."+sha)
	if err != nil {
		return "", err
	}
	for email := range strings.Lines(out) {
		if strings.TrimSpace(email) != botEmail {
			return sha, errPersonsCommits
		}
	}
	return sha, nil
}

// push sets branch to sha, or deletes it, only if it still points at was.
func (r repo) push(ctx context.Context, sha, branch, was string) error {
	ref := "refs/heads/" + branch
	_, err := r.git(ctx, nil, "push", "--quiet", "--force-with-lease="+ref+":"+was, "origin", sha+":"+ref)
	return err
}

// A marker is a branch whose only content is a commit message: state that
// outlives a run and needs no store but the repository.
func (r repo) marker(ctx context.Context, branch string) (string, error) {
	sha, err := r.remote(ctx, branch)
	if err != nil || sha == "" {
		return "", err
	}
	if _, err := r.git(ctx, nil, "fetch", "--quiet", "origin", "refs/heads/"+branch); err != nil {
		return "", err
	}
	return r.git(ctx, nil, "log", "-1", "--format=%B", sha)
}

// mark writes a marker, or removes it when message is empty.
func (r repo) mark(ctx context.Context, branch, message string) error {
	was, err := r.remote(ctx, branch)
	if err != nil || was == "" && message == "" {
		return err
	}
	sha := ""
	if message != "" {
		tree, err := r.git(ctx, nil, "hash-object", "-w", "-t", "tree", os.DevNull)
		if err != nil {
			return err
		}
		if sha, err = r.git(ctx, nil, "commit-tree", tree, "-m", message); err != nil {
			return err
		}
	}
	return r.push(ctx, sha, branch, was)
}
