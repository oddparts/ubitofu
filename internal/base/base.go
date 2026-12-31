// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package base keeps ubitofu.base.json, the record of captures not applied yet,
// and picks what a setting is compared against.
//
// The merge calls Base for every setting, Record for every setting whose code
// will equal UniFi, and Prune before writing the file.
package base

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	ctyjson "github.com/zclconf/go-cty/cty/json"

	"oddparts.dev/ubitofu/internal/value"
)

// Name is the file's name, beside the .tf files.
const Name = "ubitofu.base.json"

const version = 1

// Entry is one captured setting.
type Entry struct {
	Address, Path string
	Was           value.Value // state at capture, or NotInState
	Captured      value.Value
}

// NotInState is the state of a setting whose object is not in state, which a
// setting that state holds as null must not be taken for.
var NotInState = value.Object(map[string]value.Value{"": value.Null()})

// File is the content of the base file.
type File struct {
	Provider string
	// Held is the addresses whose deletion the limit held back and nobody has
	// released. Without it the rest of a batch would pass once some are gone.
	Held    []string
	entries map[setting]Entry
	adopted map[string][]string // by address, the unrecorded paths
}

type setting struct{ address, path string }

type document[E any] struct {
	Version  int        `json:"version"`
	Provider string     `json:"provider,omitempty"`
	Held     []string   `json:"held_deletions,omitempty"`
	Adopted  []adoption `json:"adopted,omitempty"`
	Entries  []E        `json:"entries"`
}

type adoption struct {
	Address    string   `json:"address"`
	Unrecorded []string `json:"unrecorded,omitempty"`
}

type record struct {
	Address  string         `json:"address"`
	Path     string         `json:"path"`
	Was      jsontext.Value `json:"was,omitzero"` // left out for NotInState
	Captured jsontext.Value `json:"captured"`
}

// Base returns what a setting is compared against: state, or the captured value
// until that is applied. conflict means the code or the state then moved on, for
// a person to settle. The merge must handle an Unknown code or live value itself.
func (f *File) Base(address, path string, code, state, live value.Value) (_ value.Value, conflict bool) {
	e, ok := f.entries[setting{address, path}]
	switch {
	case !ok || e.spent(code, state):
		return state, false
	case len(value.Diff(code, e.Captured)) > 0:
		return state, len(value.Diff(code, live)) > 0
	}
	return e.Captured, e.moved(state) && len(value.Diff(code, live)) > 0
}

// Pending returns a setting's capture if that is not applied yet. moved means
// that the state has changed since.
func (f *File) Pending(address, path string, code, state value.Value) (captured value.Value, moved, ok bool) {
	e, ok := f.entries[setting{address, path}]
	if !ok || e.spent(code, state) || len(value.Diff(state, e.Captured)) == 0 {
		return value.Value{}, false, false
	}
	return e.Captured, e.moved(state), true
}

// Record notes that the code holds, or is being given, the live value, captured
// or already agreeing. Secrets and unknowns are never stored. The record
// replaces those of the setting's parts, as in path.name or path[key].
func (f *File) Record(address, path string, state, live value.Value) {
	_, stateOK := state.Cty()
	_, liveOK := live.Cty()
	if !stateOK || !liveOK {
		return
	}
	maps.DeleteFunc(f.entries, func(k setting, _ Entry) bool {
		return k.address == address && within(k.path, path)
	})
	k := setting{address, path}
	_, had := f.entries[k]
	switch {
	case value.Equal(state, live):
		delete(f.entries, k)
	// Most settings of a pending import are unset: only one that was set is news.
	case value.Equal(state, NotInState) && live.Kind() == value.KindNull && (!had || f.Absent(address, path)):
		delete(f.entries, k)
	default:
		if f.entries == nil {
			f.entries = map[setting]Entry{}
		}
		f.entries[k] = Entry{Address: address, Path: path, Was: state, Captured: live}
	}
}

// Adopt notes that a new object's settings were all recorded but the unrecorded
// ones, so that any other had no value in UniFi.
func (f *File) Adopt(address string, unrecorded []string) {
	if f.adopted == nil {
		f.adopted = map[string][]string{}
	}
	f.adopted[address] = slices.Sorted(slices.Values(unrecorded))
}

// Absent reports whether a setting with no entry is known to have had no value
// in UniFi when its object was adopted.
func (f *File) Absent(address, path string) bool {
	unrecorded, ok := f.adopted[address]
	return ok && !slices.ContainsFunc(unrecorded, func(p string) bool { return p == path || within(path, p) })
}

// Unrecorded reports whether a setting had a value when its object was adopted
// that the file does not have.
func (f *File) Unrecorded(address, path string) bool {
	_, adopted := f.adopted[address]
	return adopted && !f.Absent(address, path)
}

// PruneAdopted drops the adopted objects that keep refuses, such as imported ones.
func (f *File) PruneAdopted(keep func(address string) bool) {
	maps.DeleteFunc(f.adopted, func(address string, _ []string) bool { return !keep(address) })
}

// within reports whether path is a part of the setting at parent, as in
// parent.name or parent[key].
func within(path, parent string) bool {
	rest, ok := strings.CutPrefix(path, parent)
	return ok && rest != "" && (rest[0] == '.' || rest[0] == '[')
}

// Prune drops the entries whose capture has been applied. values returns a
// setting's code and state: a state is NotInState if the object is not in it and
// Unknown to keep the entry. It reports false for a setting that is gone.
func (f *File) Prune(values func(address, path string) (code, state value.Value, ok bool)) {
	maps.DeleteFunc(f.entries, func(k setting, e Entry) bool {
		code, state, ok := values(k.address, k.path)
		return !ok || e.spent(code, state)
	})
}

// moved reports that a refresh stored a later UniFi value, or that other code was
// applied since the capture.
func (e Entry) moved(state value.Value) bool { return len(value.Diff(e.Was, state)) > 0 }

// spent reports that state holds the capture, or what the code says since. Any
// other new state came from UniFi, so the entry is still needed.
func (e Entry) spent(code, state value.Value) bool {
	return e.moved(state) && (len(value.Diff(e.Captured, state)) == 0 || value.Equal(code, state))
}

// Load reads the file at path. A missing file is an empty base. Errors never
// quote a value.
func Load(path string) (*File, error) {
	src, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &File{}, nil
	}
	if err != nil {
		return nil, err
	}
	var doc document[jsontext.Value]
	// The decoder's errors can quote the input, so none is passed on.
	if json.Unmarshal(src, &doc, json.RejectUnknownMembers(true)) != nil {
		return nil, fmt.Errorf("%s: not a valid base file: bad JSON, unknown field or duplicate field", path)
	}
	if doc.Version != version {
		return nil, fmt.Errorf("%s: unsupported version, want %d", path, version)
	}
	f := &File{Provider: doc.Provider, Held: doc.Held, entries: map[setting]Entry{}}
	for i, a := range doc.Adopted {
		if a.Address == "" {
			return nil, fmt.Errorf("%s: adopted object number %d has no address", path, i+1)
		}
		f.Adopt(a.Address, a.Unrecorded)
	}
	for i, raw := range doc.Entries {
		var id struct {
			Address string `json:"address"`
		}
		var r record
		_ = json.Unmarshal(raw, &id) // only to name the entry
		name := cmp.Or(id.Address, fmt.Sprintf("number %d", i+1))
		err := json.Unmarshal(raw, &r, json.RejectUnknownMembers(true))
		was, wasOK := NotInState, true
		if len(r.Was) > 0 {
			was, wasOK = decode(r.Was)
		}
		captured, capturedOK := decode(r.Captured)
		if err != nil || r.Address == "" || r.Path == "" || !wasOK || !capturedOK {
			return nil, fmt.Errorf("%s: entry %s: want only address, path, captured and perhaps was", path, name)
		}
		k := setting{r.Address, r.Path}
		if _, ok := f.entries[k]; ok {
			return nil, fmt.Errorf("%s: entry %s: duplicate of path %s", path, name, r.Path)
		}
		f.entries[k] = Entry{Address: r.Address, Path: r.Path, Was: was, Captured: captured}
	}
	return f, nil
}

func decode(raw jsontext.Value) (value.Value, bool) {
	ty, err := ctyjson.ImpliedType(raw)
	if err != nil {
		return value.Unknown(), false
	}
	v, err := ctyjson.Unmarshal(raw, ty)
	return value.FromCty(v), err == nil
}

// Encode returns the file's bytes, sorted by address and path.
func (f *File) Encode() ([]byte, error) {
	keys := slices.SortedFunc(maps.Keys(f.entries), func(a, b setting) int {
		return cmp.Or(cmp.Compare(a.address, b.address), cmp.Compare(a.path, b.path))
	})
	doc := document[record]{Version: version, Provider: f.Provider, Entries: []record{}}
	doc.Held = slices.Compact(slices.Sorted(slices.Values(f.Held)))
	for _, address := range slices.Sorted(maps.Keys(f.adopted)) {
		doc.Adopted = append(doc.Adopted, adoption{address, f.adopted[address]})
	}
	for _, k := range keys {
		e := f.entries[k]
		var was []byte
		if !value.Equal(e.Was, NotInState) {
			var err error
			if was, err = e.Was.MarshalJSON(); err != nil {
				return nil, err
			}
		}
		captured, err := e.Captured.MarshalJSON()
		if err != nil {
			return nil, err
		}
		doc.Entries = append(doc.Entries, record{k.address, k.path, was, captured})
	}
	out, err := json.Marshal(doc, jsontext.WithIndent("  "))
	return append(out, '\n'), err
}
