// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package merge

import (
	"maps"
	"slices"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/base"
	"oddparts.dev/ubitofu/internal/value"
)

// place is one setting: its path, and the path without element selectors.
type place struct {
	path, attr                string
	element, omitted, ignored bool
}

// key is the element key of the collection at p, or "" if p is not one.
func (p place) key(keys map[string]string) string {
	if p.element {
		return ""
	}
	return keys[p.attr]
}

type merger struct {
	base *base.File
	o    Object
	out  Result
}

// merge compares the settings of an object that exists in code and UniFi.
func merge(f *base.File, o Object, out *Result) {
	m := &merger{base: f, o: o}
	state := o.Base
	if o.Importing {
		state = value.Null() // the plan's state is only the import's own read
	}
	m.children(place{ignored: o.Ignored[""]}, state, o.Desired, o.Live)
	if slices.ContainsFunc(m.out.Decisions, func(d Decision) bool { return d.Kind == Attention }) {
		for i, d := range m.out.Decisions {
			if d.Kind == Capture {
				m.out.Decisions[i].Kind, m.out.Decisions[i].Reason = Info, Held
			}
		}
		m.out.Records = slices.DeleteFunc(m.out.Records, func(r Record) bool { return r.NeedsEdit })
	}
	out.Decisions = append(out.Decisions, m.out.Decisions...)
	out.Records = append(out.Records, m.out.Records...)
}

// before is what a setting had: its state, or for a pending import UniFi's value.
func (m *merger) before(state, live value.Value) value.Value {
	if m.o.Importing {
		return live
	}
	return state
}

// stored is a setting's state as the base file knows it.
func (m *merger) stored(state value.Value) value.Value {
	if m.o.Importing {
		return base.NotInState
	}
	return state
}

// absent reports that UniFi had no value when ubitofu wrote the import, for a
// setting without an entry that the code has gained since.
func (m *merger) absent(at place) bool {
	return m.o.Importing && !at.omitted && m.base.Absent(m.o.Address, at.path)
}

func (m *merger) setting(at place, state, desired, live value.Value) {
	_, _, pending := m.base.Pending(m.o.Address, at.path, desired, m.stored(state))
	// A capture of a whole object or element is compared whole until applied.
	if !pending && m.children(at, state, desired, live) {
		return
	}
	m.compare(at, pending, state, desired, live)
}

// children compares member by member, or element by element for a keyed
// collection. It reports false if the setting has to be compared whole.
func (m *merger) children(at place, state, desired, live value.Value) bool {
	before := m.before(state, live)
	sides := [3]value.Value{before, desired, live}
	key := at.key(m.o.Keys)
	if !splits(key, sides[:]...) {
		return false
	}
	var parts [3]map[string]value.Value
	for i, side := range sides {
		var ok bool
		if parts[i], ok = split(side, key); !ok {
			if len(value.Diff(before, desired))+len(value.Diff(before, live))+len(value.Diff(desired, live)) > 0 {
				m.say(at, Attention, UnstableKeys, value.Unknown(), value.Unknown())
			}
			return true
		}
	}
	states, _ := split(state, key)
	for _, name := range names(parts[:]...) {
		next := at.child(name, key)
		next.omitted = at.omitted || m.o.Omitted[next.path]
		next.ignored = at.ignored || m.o.Ignored[next.path]
		absent := value.Null()
		for _, part := range parts {
			if v, ok := part[name]; ok && (v.Kind() == value.KindSecret || v.Kind() == value.KindUnknown) {
				absent = value.Unknown() // a secret may be missing only because it was withheld
			}
		}
		pick := func(part map[string]value.Value) value.Value {
			if v, ok := part[name]; ok {
				return v
			}
			return absent
		}
		was := value.Null()
		if !m.o.Importing {
			was = pick(states)
		}
		m.setting(next, was, pick(parts[1]), pick(parts[2]))
	}
	return true
}

// edited returns the settings whose code changed since it was last in step with
// UniFi, for an object that UniFi no longer has.
func (m *merger) edited(at place, state, desired value.Value) []string {
	captured, _, pending := m.base.Pending(m.o.Address, at.path, desired, m.stored(state))
	key := at.key(m.o.Keys)
	switch {
	case at.ignored:
		return nil
	case pending:
		state = captured
	case splits(key, state, desired):
		states, ok := split(state, key)
		codes, codesOK := split(desired, key)
		if !ok || !codesOK {
			break
		}
		var out []string
		for _, name := range names(states, codes) {
			next := at.child(name, key)
			next.omitted = at.omitted || m.o.Omitted[next.path]
			next.ignored = m.o.Ignored[next.path]
			was, inState := states[name]
			code, inCode := codes[name]
			// A secret may be missing only because it was withheld.
			if !inState && code.Kind() == value.KindSecret || !inCode && was.Kind() == value.KindSecret {
				continue
			}
			out = append(out, m.edited(next, orNull(states, name), orNull(codes, name))...)
		}
		return out
	}
	// Diff skips a value that only an apply gives. One the code gives is an edit.
	changed := len(value.Diff(state, desired)) > 0 || m.o.Unresolved[at.path] ||
		desired.Kind() == value.KindUnknown && state.Kind() != value.KindUnknown
	// What the code leaves out is the provider's default, unless it was removed.
	if at.omitted && desired.Kind() != value.KindNull || !changed {
		return nil
	}
	return []string{at.path}
}

func (m *merger) compare(at place, pending bool, state, desired, live value.Value) {
	before := m.before(state, live)
	switch {
	case m.o.Unproven[at.path]:
		m.say(at, Attention, SecretChanged, value.Unknown(), value.Unknown())
		return
	case at.ignored:
		if len(value.Diff(before, live)) > 0 {
			m.say(at, Info, Ignored, desired, live)
		}
		return
	case live.Kind() == value.KindUnknown:
		if !at.omitted || before.Kind() != value.KindUnknown {
			m.say(at, Info, SecretWithheld, value.Unknown(), value.Unknown())
		}
		return
	}
	from, conflict := m.base.Base(m.o.Address, at.path, desired, m.stored(state), live)
	if value.Equal(from, base.NotInState) {
		from = live // no capture: a difference is an ordinary code change
		if live.Kind() != value.KindSecret && m.absent(at) {
			from = value.Null()
		}
		conflict = conflict || !at.omitted && live.Kind() != value.KindNull && m.base.Unrecorded(m.o.Address, at.path) && len(value.Diff(desired, live)) > 0
	}
	if !pending {
		if rebuilt, moved, ok := m.fromParts(at, state, desired); ok {
			// As for one capture: the code or the state moving past it is a conflict.
			from, conflict = rebuilt, moved || len(value.Diff(desired, rebuilt)) > 0
		}
	}
	// A pending import has no earlier value to show who unset a setting, and
	// applying it would revert UniFi's.
	revert := m.o.Importing && at.omitted
	switch {
	// The base holds no secret, so whether UniFi rotated this one cannot be told.
	case m.o.Importing && secretDiffers(desired, live):
		m.say(at, Attention, SecretChanged, value.Unknown(), value.Unknown())
	case live.Kind() == value.KindSecret:
		unseen := from.Kind() == value.KindUnknown && desired.Kind() == value.KindSecret
		if !value.Equal(desired, live) && (unseen || len(value.Diff(from, live)) > 0) {
			m.say(at, Attention, SecretChanged, value.Unknown(), value.Unknown())
		}
	case desired.Kind() == value.KindUnknown:
		switch {
		case len(value.Diff(from, live)) == 0:
		case at.omitted:
			m.say(at, Info, Unmanaged, from, live)
		default:
			m.say(at, Attention, UnknownCode, desired, live)
		}
	case len(value.Diff(desired, live)) == 0:
		unset := at.omitted && desired.Kind() == value.KindNull
		switch {
		// Diff skips unknowns inside a list, which may hide UniFi's edit.
		case !at.omitted && !value.Equal(desired, live) && len(value.Diff(from, live)) > 0:
			m.say(at, Attention, UnknownCode, desired, live)
		case at.omitted && len(value.Diff(from, live)) > 0:
			m.say(at, Info, Unmanaged, from, live)
			// Unrecorded, UniFi setting it again would read as a code change.
			if unset {
				m.record(at, state, live, false)
			}
		case !at.omitted || pending || value.Equal(state, live):
			m.record(at, state, live, false)
		}
	case conflict:
		m.say(at, Attention, Conflict, desired, live)
	case len(value.Diff(from, live)) == 0 && !revert:
		// A code change, for apply.
	case len(value.Diff(from, desired)) > 0 && !revert:
		m.say(at, Attention, Conflict, desired, live)
	case secretDiffers(from, live):
		m.say(at, Attention, SecretChanged, value.Unknown(), value.Unknown())
	default:
		m.say(at, Capture, LiveChange, desired, live)
		m.record(at, state, live, true)
	}
}

// fromParts rebuilds what a setting compared whole is compared against from the
// pending captures of its parts. It reports false if none is pending, and moved
// if the state of one has changed since.
func (m *merger) fromParts(at place, state, desired value.Value) (_ value.Value, moved, found bool) {
	key := at.key(m.o.Keys)
	states, ok := split(state, key)
	codes, codesOK := split(desired, key)
	if !ok || !codesOK {
		return value.Value{}, false, false
	}
	parts := map[string]value.Value{}
	for _, name := range names(states, codes) {
		next := at.child(name, key)
		was, code := orNull(states, name), orNull(codes, name)
		part, past, pending := m.base.Pending(m.o.Address, next.path, code, m.stored(was))
		if !pending {
			part, past, pending = m.fromParts(next, was, code)
		}
		moved = moved || past
		switch {
		case pending:
		case m.absent(next):
			part = value.Null()
		default:
			part = m.before(was, code) // a pending import's code is all there is
		}
		found = found || pending
		parts[name] = part
	}
	if key == "" {
		return value.Object(parts), moved, found
	}
	// In the code's order, with those it lacks last: lists compare by position.
	var elements []value.Value
	for _, element := range append(desired.Elements(), state.Elements()...) {
		name := selector(element, key)
		if part, ok := parts[name]; ok && part.Kind() != value.KindNull {
			elements = append(elements, part)
		}
		delete(parts, name)
	}
	return value.List(elements...), moved, found
}

func orNull(parts map[string]value.Value, name string) value.Value {
	if v, ok := parts[name]; ok {
		return v
	}
	return value.Null()
}

// names returns the names in any of parts, sorted.
func names(parts ...map[string]value.Value) []string {
	var out []string
	for _, part := range parts {
		out = slices.AppendSeq(out, maps.Keys(part))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (m *merger) say(at place, kind Kind, reason string, code, live value.Value) {
	m.out.Decisions = append(m.out.Decisions, Decision{
		Kind: kind, Reason: reason, Address: m.o.Address, Type: m.o.Type, Path: at.path, Old: code, New: live,
	})
}

func (m *merger) record(at place, state, live value.Value, needsEdit bool) {
	m.out.Records = append(m.out.Records, Record{m.o.Address, at.path, m.stored(state), live, needsEdit})
}

// secretDiffers reports a difference at a secret inside a list or object.
func secretDiffers(a, b value.Value) bool {
	at := func(v value.Value, path cty.Path) value.Value {
		for _, step := range path {
			switch step := step.(type) {
			case cty.GetAttrStep:
				v = v.Members()[step.Name]
			case cty.IndexStep:
				i, _ := step.Key.AsBigFloat().Int64()
				v = v.Elements()[i]
			}
		}
		return v
	}
	return slices.ContainsFunc(value.Diff(a, b), func(path cty.Path) bool {
		return at(a, path).Kind() == value.KindSecret || at(b, path).Kind() == value.KindSecret
	})
}

// splits reports whether every side is an object, or with an element key a
// collection or absent.
func splits(key string, sides ...value.Value) bool {
	return !slices.ContainsFunc(sides, func(v value.Value) bool {
		if key == "" {
			return v.Kind() != value.KindObject
		}
		return v.Kind() != value.KindList && v.Kind() != value.KindNull
	})
}

// split returns the members of an object, or with an element key the elements
// of a collection by key. It reports false if a key is missing or repeated.
func split(v value.Value, key string) (map[string]value.Value, bool) {
	if key == "" {
		return v.Members(), true
	}
	out := map[string]value.Value{}
	for _, element := range v.Elements() {
		k := element.Members()[key]
		name := selector(element, key)
		if _, ok := out[name]; ok || k.Kind() != value.KindScalar {
			return nil, false
		}
		out[name] = element
	}
	return out, true
}

func selector(element value.Value, key string) string {
	return key + "=" + element.Members()[key].String()
}

func (p place) child(name, key string) place {
	switch {
	case key != "":
		p.path += "[" + name + "]"
		p.element = true
		return p
	case name == "" || strings.ContainsAny(name, `.[]"`):
		name = "[" + value.FromCty(cty.StringVal(name)).String() + "]"
	case p.path != "":
		name = "." + name
	}
	p.path += name
	p.element = false
	p.attr = strings.TrimPrefix(p.attr+name, ".")
	return p
}

// Member is the path of a member of the object at path, as decisions spell it.
func Member(path, name string) string { return place{path: path}.child(name, "").path }

// Element is the path of one element of the keyed collection at path.
func Element(path, key string, element value.Value) string {
	return place{path: path}.child(selector(element, key), key).path
}

// walk visits every setting below v, whole objects and elements included, and
// does not descend where visit returns false. whole means it is compared whole.
func walk(at place, v value.Value, keys map[string]string, visit func(at place, v value.Value, whole bool) bool) {
	key := at.key(keys)
	parts, ok := split(v, key)
	if !splits(key, v) || !ok {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(parts)) {
		next, child := at.child(name, key), parts[name]
		_, ok := split(child, next.key(keys))
		if visit(next, child, !splits(next.key(keys), child) || !ok) {
			walk(next, child, keys, visit)
		}
	}
}

// Adopted returns the records for a resource being added from a provider read.
// Without them a later UniFi edit, before the import, would look like a code edit.
func Adopted(address string, read value.Value, keys map[string]string, omitted map[string]bool) []Record {
	var out []Record
	walk(place{}, read, keys, func(at place, v value.Value, whole bool) bool {
		if whole && !omitted[at.path] && v.Kind() != value.KindNull {
			out = append(out, Record{address, at.path, base.NotInState, v, true})
		}
		return !omitted[at.path]
	})
	return out
}

// Unrecorded returns the settings a new object has in UniFi that written, what
// the code says, lacks or cannot give to the base file.
func Unrecorded(read, written value.Value, keys map[string]string) []string {
	settings := map[string]value.Value{}
	walk(place{}, written, keys, func(at place, v value.Value, _ bool) bool {
		settings[at.path] = v
		return true
	})
	var out []string
	walk(place{}, read, keys, func(at place, v value.Value, whole bool) bool {
		in, ok := settings[at.path]
		_, storable := in.Cty()
		if v.Kind() != value.KindNull && (!ok || whole && !storable) {
			out = append(out, at.path)
			return false
		}
		return true
	})
	return out
}

// Prune drops applied entries, settings that state, code and UniFi all lack, and
// addresses not in objects (give it the whole module). Call it before Record.
func Prune(f *base.File, objects []Object) {
	type sides struct{ state, code, live map[string]value.Value }
	all := map[string]sides{}
	for _, o := range objects {
		if o.Desired.Kind() == value.KindNull {
			continue
		}
		index := func(v value.Value) map[string]value.Value {
			out := map[string]value.Value{}
			walk(place{}, v, o.Keys, func(at place, v value.Value, _ bool) bool {
				out[at.path] = v
				return true
			})
			return out
		}
		s := sides{code: index(o.Desired), live: index(o.Live)}
		if !o.Importing {
			s.state = index(o.Base)
		}
		all[o.Address] = s
	}
	f.Prune(func(address, path string) (code, state value.Value, ok bool) {
		s := all[address]
		for _, side := range []map[string]value.Value{s.state, s.code, s.live} {
			_, has := side[path]
			ok = ok || has
		}
		if state = base.NotInState; s.state != nil {
			state = orNull(s.state, path)
		}
		return orNull(s.code, path), state, ok
	})
	f.PruneAdopted(func(address string) bool {
		s, ok := all[address]
		return ok && s.state == nil
	})
}
