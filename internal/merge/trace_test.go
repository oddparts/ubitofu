// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package merge

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"oddparts.dev/ubitofu/internal/base"
	"oddparts.dev/ubitofu/internal/value"
)

// One setting with three values or none, in every order of UI edit, code edit,
// refresh, reconcile, dry run and apply, through the real Decide, Prune and Record.
// Visiting each situation once covers traces of any length.

const none = 'D' // the setting, element or nested object is absent

type situation struct {
	code, state, live byte   // state 0 = the object is not in state
	seen              byte   // the UI value at the last reconcile or apply
	base              string // the base file; "" has no entries
	ui                bool   // live was set in the UI and the code has not held it since
	hand              bool   // somebody has edited the code
	waiting           bool   // something captured since the last apply
	refreshed         bool   // a refresh stored a UI edit nobody had captured
}

// shape is where in an object the setting lives.
type shape struct {
	object  func(byte) value.Value
	keys    map[string]string
	omitted string // the path the code does not write when it holds none
}

func letter(b byte) value.Value {
	if b == none {
		return null
	}
	return str(string(b))
}

var shapes = map[string]shape{
	"scalar": {
		object:  func(b byte) value.Value { return obj(m{"name": letter(b)}) },
		omitted: "name",
	},
	"keyed element": {
		object: func(b byte) value.Value {
			if b == none {
				return obj(m{"p": list()})
			}
			return obj(m{"p": list(port(1, string(b)))})
		},
		keys:    map[string]string{"p": "index"},
		omitted: "p[index=1]",
	},
	"nested object": {
		object: func(b byte) value.Value {
			if b == none {
				return obj(m{"o": null})
			}
			return obj(m{"o": name(string(b))})
		},
		omitted: "o",
	},
	"element in a nested object": {
		object: func(b byte) value.Value {
			if b == none {
				return obj(m{"o": null})
			}
			return obj(m{"o": obj(m{"p": list(port(2, "x"), port(1, string(b)))})})
		},
		keys:    map[string]string{"o.p": "index"},
		omitted: "o",
	},
}

func (s shape) planned(at situation) Object {
	state := at.state
	if state == 0 {
		state = at.live // a pending import's state is the import's own read
	}
	o := object(s.object(state), s.object(at.code), s.object(at.live))
	o.Importing, o.Keys = at.state == 0, s.keys
	if at.code == none {
		o.Omitted = map[string]bool{s.omitted: true}
	}
	return o
}

// files keeps each base file met, so that a situation is a comparable value.
type files struct {
	t    *testing.T
	path string
}

func (f files) load(encoded string) *base.File {
	if encoded == "" {
		return &base.File{}
	}
	if err := os.WriteFile(f.path, []byte(encoded), 0o600); err != nil {
		f.t.Fatal(err)
	}
	loaded, err := base.Load(f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	return loaded
}

// write is the base file after a run that writes it.
func (f files) write(encoded string, o Object, records []Record) string {
	file := f.load(encoded)
	Prune(file, []Object{o})
	for _, r := range records {
		file.Record(r.Address, r.Path, r.State, r.Live)
	}
	out, err := file.Encode()
	if err != nil {
		f.t.Fatal(err)
	}
	if entries(f.t, file) == 0 {
		return ""
	}
	return string(out)
}

// adopt is the base file after a run that takes the object into the code.
func (f files) adopt(s shape, v byte) string {
	file := &base.File{}
	for _, r := range Adopted(addr, s.object(v), s.keys, nil) {
		file.Record(r.Address, r.Path, r.State, r.Live)
	}
	file.Adopt(addr, Unrecorded(s.object(v), s.object(v), s.keys))
	out, err := file.Encode()
	if err != nil {
		f.t.Fatal(err)
	}
	return string(out)
}

// pending reports a capture whose apply is still to come.
func (f files) pending(s shape, at situation) bool {
	o, file := s.planned(at), f.load(at.base)
	n := entries(f.t, file)
	Prune(file, []Object{o})
	return n > 0 && entries(f.t, file) == n
}

// outcome is one reconcile of a situation, which only the code, state, live value and
// base file decide.
type outcome struct {
	attention, capture bool
	written            string // the base file after the run, if it writes
}

func (f files) reconcile(s shape, at situation, ignoreBase bool) (out outcome) {
	o := s.planned(at)
	file := f.load(at.base)
	if ignoreBase {
		file = &base.File{}
	}
	got := Decide(Input{Objects: []Object{o}, Base: file})
	for _, d := range got.Decisions {
		out.attention = out.attention || d.Kind == Attention
		out.capture = out.capture || d.Kind == Capture
	}
	out.written = f.write(at.base, o, got.Records)
	return out
}

// found holds the shortest trace of each failure, "" for none.
type found struct{ lost, falseConflict, leftover string }

func explore(t *testing.T, s shape, ignoreBase bool) (out found) {
	f := files{t, filepath.Join(t.TempDir(), base.Name)}
	type node struct {
		at    situation
		trace string
	}
	queue := []node{{situation{code: 'A', state: 'A', live: 'A', seen: 'A'}, "start"}}
	// Adopted and written to code, import not applied.
	for _, v := range []byte{'A', none} {
		at := situation{code: v, live: v, seen: v}
		at.base = f.adopt(s, v)
		queue = append(queue, node{at, fmt.Sprintf("import %c", v)})
	}
	runs := map[situation]outcome{}
	seen := map[situation]bool{}
	for len(queue) > 0 && (!ignoreBase || out.lost == "") {
		from := queue[0]
		queue = queue[1:]
		step := func(at situation, what string) {
			if !seen[at] {
				seen[at] = true
				queue = append(queue, node{at, from.trace + what})
			}
		}
		at := from.at
		for _, v := range []byte("ABC" + string(none)) {
			if v != at.live {
				next := at
				next.live, next.ui = v, v != at.code && v != at.seen
				step(next, fmt.Sprintf(" ui=%c", v))
			}
			if v != at.code {
				next := at
				next.code, next.hand = v, true
				next.ui = next.ui && v != next.live
				step(next, fmt.Sprintf(" code=%c", v))
			}
		}

		// An apply -refresh-only without a gate. With no capture pending it leaves
		// no trace of who made the change, so only then can nothing be tested.
		if at.state != 0 && at.state != at.live && at.waiting && f.pending(s, at) {
			next := at
			next.state, next.refreshed = at.live, at.refreshed || at.ui
			step(next, " refresh")
		}

		key := situation{code: at.code, state: at.state, live: at.live, base: at.base}
		got, ok := runs[key]
		if !ok {
			got = f.reconcile(s, key, ignoreBase)
			runs[key] = got
		}
		if at.code == at.state && at.state == at.live && got.written != "" {
			out.leftover = cmp.Or(out.leftover, from.trace+" reconcile")
		}
		for _, mode := range []string{" reconcile", " reconcile+apply", " dry-run+apply"} {
			next := at
			write, apply := mode != " dry-run+apply", mode != " reconcile"
			// Any run that is not dry may write the file, for this object or another.
			if write {
				next.base = got.written
				next.waiting = at.waiting && got.attention || !got.attention && got.written != ""
			}
			switch {
			case got.attention:
				if !at.hand && !at.refreshed {
					out.falseConflict = cmp.Or(out.falseConflict, from.trace+mode)
				}
				// Left for a person: no apply, and UniFi's value is not taken in.
				if mode == " reconcile" {
					step(next, mode)
				}
				continue
			case got.capture:
				if !write {
					continue // a pending capture stops the apply
				}
				next.code, next.ui = at.live, false
			case at.code == at.live:
			default:
				if at.ui {
					out.lost = cmp.Or(out.lost, from.trace+mode)
				}
			}
			next.seen = next.live
			next.refreshed = next.refreshed && !write
			if apply {
				next.state, next.live, next.seen, next.ui = next.code, next.code, next.code, false
				next.waiting, next.refreshed = false, false
			}
			step(next, mode)
		}
	}
	return out
}

func TestTraces(t *testing.T) {
	t.Parallel()
	for name, s := range shapes {
		got := explore(t, s, false)
		if got.lost != "" {
			t.Errorf("%s: UI edit taken for a code change: %s", name, got.lost)
		}
		if got.falseConflict != "" {
			t.Errorf("%s: conflict without a code edit: %s", name, got.falseConflict)
		}
		if got.leftover != "" {
			t.Errorf("%s: entry left when code, state and UniFi agree: %s", name, got.leftover)
		}
	}
}

// TestTracesDetectLoss shows the trace test can fail.
func TestTracesDetectLoss(t *testing.T) {
	t.Parallel()
	for name, s := range shapes {
		if got := explore(t, s, true); got.lost == "" {
			t.Errorf("%s: no UI edit lost without the base file", name)
		}
	}
}
