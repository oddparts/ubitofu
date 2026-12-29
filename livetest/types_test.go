// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"slices"
	"strings"
	"testing"
)

// step runs part of a longer scenario as a subtest that owns the sandbox's failures.
func step(t *testing.T, s *Sandbox, name string, f func(t *testing.T)) {
	t.Run(name, func(sub *testing.T) {
		parent := s.t
		s.t = sub
		defer func() { s.t = parent }()
		f(sub)
	})
}

func has(items []Item, address string) bool {
	return slices.ContainsFunc(items, func(i Item) bool { return i.Address == address })
}

func kebab(k kind) string { return strings.ReplaceAll(strings.TrimPrefix(k.typ, "unifi_"), "_", "-") }

// The UI edits, adds and deletes; reconcile follows each, and the plan stays empty.
func TestTypes(t *testing.T) {
	for _, k := range allKinds {
		t.Run(k.typ, func(t *testing.T) { followUI(t, k) })
	}
}

func followUI(t *testing.T, k kind) {
	c := controllers.Controller(t)
	ui := newUI(t, c)
	on := site{t, ui}
	edited := k.add(on, "alpha-"+kebab(k), 1)
	deleted := k.add(on, "bravo-"+kebab(k), 2)
	s := newSandbox(t, c)
	s.Secrets["alpha"], s.Secrets["bravo"], s.Secrets["charlie"] = passphrase("alpha-"+kebab(k)),
		passphrase("bravo-"+kebab(k)), passphrase("charlie-"+kebab(k))

	_, noise := s.Adopt("reconcile")
	editedAt := s.Address(k.typ, k.importID(edited))
	deletedAt := s.Address(k.typ, k.importID(deleted))
	if editedAt == "" || deletedAt == "" {
		t.Fatalf("reconcile did not take both objects: %q %q\n%s", editedAt, deletedAt, scrub(s.code()))
	}

	step(t, s, "edit", func(t *testing.T) {
		patch, want := k.edit(1)
		ui.edit(t, k.collection, idOf(edited), patch)
		r := s.Take("reconcile")
		if !has(r.reason("live_only_change"), editedAt) {
			t.Errorf("no captured change reported for %s: %s", editedAt, scrub(string(r.Raw)))
		}
		s.Holds(editedAt, want...)
		s.Clean("after capturing the edit", noise)
	})
	step(t, s, "add", func(t *testing.T) {
		added := k.add(site{t, ui}, "charlie-"+kebab(k), 3)
		r := s.Take("reconcile")
		at := s.Address(k.typ, k.importID(added))
		if at == "" || !has(r.reason("live_resource_new"), at) {
			t.Fatalf("the new object was not adopted (%q): %s", at, scrub(string(r.Raw)))
		}
		s.Clean("before applying the import", noise)
		s.Apply()
		s.Clean("after applying the import", noise)
	})
	step(t, s, "delete", func(t *testing.T) {
		k.delete(site{t, ui}, deleted)
		r := s.Take("reconcile")
		if !has(r.reason("controller_resource_deleted"), deletedAt) {
			t.Errorf("no deletion reported for %s: %s", deletedAt, scrub(string(r.Raw)))
		}
		if s.Block(deletedAt) != "" || s.Address(k.typ, k.importID(deleted)) != "" {
			t.Errorf("%s is still in the code:\n%s", deletedAt, scrub(s.code()))
		}
		s.Clean("after capturing the deletion", noise)
	})
	step(t, s, "settled", func(*testing.T) {
		before := s.Files()
		s.Take("reconcile")
		s.Unchanged(before)
	})
}
