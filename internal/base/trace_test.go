// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package base

import (
	"fmt"
	"testing"

	"oddparts.dev/ubitofu/internal/value"
)

// One three-valued setting, in every order of UI edit, code edit, reconcile,
// dry run and apply. Visiting each situation once covers traces of any length.

type situation struct {
	code, state, live byte // state 0 = the object is not in state
	seen              byte // the UI value at the last reconcile or apply
	was, captured     byte // the base entry; captured 0 = none
	ui                bool // live was set in the UI and the code has not held it since
	hand              bool // somebody has edited the code
}

// rules switches off parts of the design, to show that the trace test notices.
type rules struct{ conflicts, recordAgreement bool }

func val(b byte) value.Value {
	if b == 0 {
		return NotInState
	}
	return str(string(b))
}

func unval(v value.Value) byte {
	if c, ok := v.Cty(); ok && !value.Equal(v, NotInState) {
		return c.AsString()[0]
	}
	return 0
}

func (s situation) file() *File {
	f := &File{}
	if s.captured != 0 {
		f.Record("a.b", "p", val(s.was), val(s.captured))
	}
	return f
}

func (s *situation) keep(f *File) {
	e, ok := f.entries[setting{"a.b", "p"}]
	s.was, s.captured = 0, 0
	if ok {
		s.was, s.captured = unval(e.Was), unval(e.Captured)
	}
}

// explore returns the shortest trace that reverts a UI edit, and the shortest
// that raises a conflict although nobody edited the code. "" means none.
func explore(r rules) (lost, falseConflict string) {
	type node struct {
		s     situation
		trace string
	}
	queue := []node{
		{s: situation{code: 'A', state: 'A', live: 'A', seen: 'A'}},
		// Adopted and written to code, import not applied.
		{s: situation{code: 'A', live: 'A', seen: 'A', captured: 'A'}},
	}
	seen := map[situation]bool{}
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		step := func(s situation, what string) {
			if !seen[s] {
				seen[s] = true
				queue = append(queue, node{s, at.trace + what})
			}
		}
		s := at.s
		for _, v := range []byte("ABC") {
			if v != s.live {
				n := s
				n.live, n.ui = v, v != s.code && v != s.seen
				step(n, fmt.Sprintf(" ui=%c", v))
			}
			if v != s.code {
				n := s
				n.code, n.hand = v, true
				n.ui = n.ui && v != n.live
				step(n, fmt.Sprintf(" code=%c", v))
			}
		}

		// Another setting can cause the file to be written at any time.
		pruned, f := s, s.file()
		f.Prune(func(string, string) (value.Value, value.Value, bool) { return val(s.code), val(s.state), true })
		pruned.keep(f)
		step(pruned, " prune")

		f = s.file()
		got, conflict := f.Base("a.b", "p", val(s.code), val(s.state), val(s.live))
		base := unval(got)
		if !r.conflicts && conflict {
			base, conflict = s.state, false
		}
		for _, mode := range []string{" reconcile", " reconcile+apply", " dry-run+apply"} {
			n, f := s, s.file()
			write, apply := mode != " dry-run+apply", mode != " reconcile"
			switch {
			case s.code == s.live:
				if write && r.recordAgreement {
					f.Record("a.b", "p", val(s.state), val(s.live))
					n.keep(f)
				}
			case !conflict && s.code == base:
				if !write {
					continue // a pending capture stops the apply
				}
				f.Record("a.b", "p", val(s.state), val(s.live))
				n.keep(f)
				n.code, n.ui = s.live, false
			case !conflict && s.live == base:
				if s.ui && lost == "" {
					lost = at.trace + mode
				}
			default:
				if !s.hand && falseConflict == "" {
					falseConflict = at.trace + mode
				}
				continue // left for a person: no apply
			}
			n.seen = n.live
			if apply {
				n.state, n.live, n.seen, n.ui = n.code, n.code, n.code, false
			}
			step(n, mode)
		}
	}
	return lost, falseConflict
}

func TestTraces(t *testing.T) {
	lost, falseConflict := explore(rules{conflicts: true, recordAgreement: true})
	if lost != "" {
		t.Errorf("UI edit taken for a code change:%s", lost)
	}
	if falseConflict != "" {
		t.Errorf("conflict without a code edit:%s", falseConflict)
	}
}

// TestTracesDetectLoss shows the trace test can fail.
func TestTracesDetectLoss(t *testing.T) {
	for name, r := range map[string]rules{
		"no conflict check":       {recordAgreement: true},
		"no record when agreeing": {conflicts: true},
		"neither":                 {},
	} {
		lost, _ := explore(r)
		if lost == "" {
			t.Errorf("%s: no UI edit lost", name)
		}
		t.Logf("%s:%s", name, lost)
	}
}
