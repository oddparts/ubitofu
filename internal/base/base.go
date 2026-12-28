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
	Was           value.Value // state at capture; Null if the object was not in state
	Captured      value.Value
}

// File is the content of the base file.
type File struct {
	Provider string
	entries  map[setting]Entry
}

type setting struct{ address, path string }

type document[E any] struct {
	Version  int    `json:"version"`
	Provider string `json:"provider,omitempty"`
	Entries  []E    `json:"entries"`
}

type record struct {
	Address  string         `json:"address"`
	Path     string         `json:"path"`
	Was      jsontext.Value `json:"was"`
	Captured jsontext.Value `json:"captured"`
}

// Base returns what a setting is compared against: state, or the captured value
// until that is applied. conflict means the code then moved on, for a person to
// settle. The merge must handle an Unknown code or live value itself.
func (f *File) Base(address, path string, code, state, live value.Value) (_ value.Value, conflict bool) {
	e, ok := f.entries[setting{address, path}]
	if !ok || e.applied(state) {
		return state, false
	}
	if len(value.Diff(code, e.Captured)) == 0 {
		return e.Captured, false
	}
	return state, len(value.Diff(code, live)) > 0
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
		rest, ok := strings.CutPrefix(k.path, path)
		return ok && k.address == address && rest != "" && (rest[0] == '.' || rest[0] == '[')
	})
	switch k := (setting{address, path}); {
	case value.Equal(state, live):
		delete(f.entries, k)
	default:
		if f.entries == nil {
			f.entries = map[setting]Entry{}
		}
		f.entries[k] = Entry{Address: address, Path: path, Was: state, Captured: live}
	}
}

// Prune drops the entries whose capture has been applied. state returns a
// setting's state value: Null if the object is not in state, Unknown to keep it.
func (f *File) Prune(state func(address, path string) value.Value) {
	maps.DeleteFunc(f.entries, func(k setting, e Entry) bool { return e.applied(state(k.address, k.path)) })
}

func (e Entry) applied(state value.Value) bool { return len(value.Diff(e.Was, state)) > 0 }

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
	f := &File{Provider: doc.Provider, entries: map[setting]Entry{}}
	for i, raw := range doc.Entries {
		var id struct {
			Address string `json:"address"`
		}
		var r record
		_ = json.Unmarshal(raw, &id) // only to name the entry
		name := cmp.Or(id.Address, fmt.Sprintf("number %d", i+1))
		err := json.Unmarshal(raw, &r, json.RejectUnknownMembers(true))
		was, wasOK := decode(r.Was)
		captured, capturedOK := decode(r.Captured)
		if err != nil || r.Address == "" || r.Path == "" || !wasOK || !capturedOK {
			return nil, fmt.Errorf("%s: entry %s: want only address, path, was and captured, all set", path, name)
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
	for _, k := range keys {
		e := f.entries[k]
		was, err := e.Was.MarshalJSON()
		if err != nil {
			return nil, err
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
