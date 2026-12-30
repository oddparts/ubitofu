// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	runner "oddparts.dev/ubitofu/internal/tofu"
)

// change is what an apply would do to one resource.
type change struct {
	actions []string
	attrs   []string // top-level attributes it would change
	// What it would write, and what of that is not known yet. They can be
	// secret, so nothing may print them.
	after, unknown map[string]any
}

// proposes reports whether two plans give attr the same value. With clock, one
// that is not known yet can be the time, and so is never the same.
func (c change) proposes(other change, attr string, clock bool) bool {
	unknown := c.unknown[attr]
	return reflect.DeepEqual(c.after[attr], other.after[attr]) && reflect.DeepEqual(unknown, other.unknown[attr]) &&
		(!clock || !hasUnknown(unknown))
}

// hasUnknown reports whether anything is true in a value shaped like after_unknown.
func hasUnknown(mask any) bool {
	switch mask := mask.(type) {
	case []any:
		return slices.ContainsFunc(mask, hasUnknown)
	case map[string]any:
		return slices.ContainsFunc(slices.Collect(maps.Values(mask)), hasUnknown)
	}
	return mask == true
}

// plan returns every resource the next apply would change. The plan file holds
// secrets, so it lives outside the repository and only as long as this call.
func plan(ctx context.Context, dir string) (map[string]change, error) {
	tmp, err := os.MkdirTemp("", "ubitofu-plan-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	file := filepath.Join(tmp, "plan")
	if _, err := tofu(ctx, dir, "plan", "-input=false", "-no-color", "-out="+file); err != nil {
		return nil, err
	}
	out, err := tofu(ctx, dir, "show", "-json", file)
	if err != nil {
		return nil, err
	}
	return changes(out)
}

// tofu returns a command's output. Its errors say no more than ubitofu's own do.
func tofu(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "tofu", args...)
	cmd.Dir = dir
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("tofu %s: %w%s", args[0], err, runner.Diagnostics(errOut.String(), os.Environ()))
	}
	return out.Bytes(), nil
}

func changes(show []byte) (map[string]change, error) {
	var doc struct {
		Format  string `json:"format_version"`
		Changes []struct {
			Address string `json:"address"`
			Change  struct {
				Actions []string       `json:"actions"`
				Before  map[string]any `json:"before"`
				After   map[string]any `json:"after"`
				Unknown map[string]any `json:"after_unknown"`
			} `json:"change"`
		} `json:"resource_changes"`
	}
	decoder := json.NewDecoder(bytes.NewReader(show))
	decoder.UseNumber() // a float would round a long number
	if err := decoder.Decode(&doc); err != nil || doc.Format == "" {
		return nil, fmt.Errorf("tofu show -json: not a plan")
	}
	out := map[string]change{}
	for _, rc := range doc.Changes {
		if slices.Equal(rc.Change.Actions, []string{"no-op"}) {
			continue
		}
		c := change{actions: rc.Change.Actions, after: rc.Change.After, unknown: rc.Change.Unknown}
		names := map[string]bool{}
		for _, side := range []map[string]any{rc.Change.Before, rc.Change.After, rc.Change.Unknown} {
			for name := range side {
				names[name] = true
			}
		}
		for name := range names {
			unknown := rc.Change.Unknown[name]
			if unknown != nil && unknown != false && !reflect.DeepEqual(unknown, map[string]any{}) ||
				!reflect.DeepEqual(rc.Change.Before[name], rc.Change.After[name]) {
				c.attrs = append(c.attrs, name)
			}
		}
		slices.Sort(c.attrs)
		out[rc.Address] = c
	}
	return out, nil
}

// unsettled says why a capture did more than record: after it, a plan may only
// propose what it proposed before, and nothing about a captured setting. clock says
// that the code calls timestamp().
func unsettled(clock bool, before, after map[string]change, captured map[string][]string) []string {
	var out []string
	for address, a := range after {
		b, was := before[address]
		switch {
		case !was:
			out = append(out, fmt.Sprintf("%s: the plan would now %s it", address, strings.Join(a.actions, " and ")))
			continue
		case !slices.Equal(a.actions, b.actions):
			out = append(out, fmt.Sprintf("%s: the plan changed from %s to %s", address,
				strings.Join(b.actions, " and "), strings.Join(a.actions, " and ")))
			continue
		}
		for _, attr := range a.attrs {
			switch {
			case slices.Contains(captured[address], attr):
				out = append(out, fmt.Sprintf("%s: the plan still changes the captured setting %s", address, attr))
			case !slices.Contains(b.attrs, attr):
				out = append(out, fmt.Sprintf("%s: the plan would now change %s", address, attr))
			case !a.proposes(b, attr, clock):
				out = append(out, fmt.Sprintf("%s: the plan would now give %s another value", address, attr))
			}
		}
	}
	slices.Sort(out)
	return out
}
