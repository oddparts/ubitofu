// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package report says what one run did and what a person has to do about it.
// Settings reach it only as value.Value, which never prints a secret.
package report

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/coverage"
	"oddparts.dev/ubitofu/internal/edit"
	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/policy"
	"oddparts.dev/ubitofu/internal/value"
)

// Reason codes for what happens after the merge.
const (
	EditRefused    = "edit_refused"           // a change could not be made to the code
	ImportRefused  = "import_refused"         // the provider could not read a new object
	VariableNeeded = "secret_variable_needed" // a new object reads a secret from a variable
	ListingFailed  = "listing_failed"         // UniFi could not list a type
)

// Object says where an address is and what UniFi calls it.
type Object struct {
	Name value.Value
	File string
	Line int
}

// Refused names a decision not carried out, by Type and ImportID for a new object,
// else Address and Path. None of the object's other captures may have been written.
type Refused struct {
	Address, Type, ImportID, Path string
	Reason                        string // EditRefused if empty
	edit.Refusal
}

// Variable is a secret a person has to supply for a new object.
type Variable struct{ Address, Path, Name string }

// Generate is the Command of a generate run.
const Generate = "generate"

// Report is the outcome of one run.
type Report struct {
	Command         string // "reconcile" if empty
	DryRun          bool
	Changed         bool // a .tf file changed, or would
	CoverageChanged bool
	ChangedPaths    []string
	Decisions       []merge.Decision // an Adopt carries the address it was given
	Objects         map[string]Object
	Refused         []Refused
	Variables       []Variable
	Unread          map[string]string // types UniFi could not list, and its error
	NotCovered      coverage.Report
	Err             error // what stopped the run
}

// Exit is the process exit code. detailed is --detailed-exitcode.
func (r Report) Exit(detailed bool) int {
	switch {
	case r.Err != nil:
		return 1
	case slices.ContainsFunc(r.items(), func(i item) bool { return i.Severity == blocking }):
		return 3
	case detailed && r.Changed:
		return 4
	}
	return 0
}

// item is one entry of the JSON output; the human text is made from the same.
type item struct {
	Severity string          `json:"severity"`
	Reason   string          `json:"reason_code"`
	Address  *string         `json:"address"`
	Type     string          `json:"type,omitempty"`
	ImportID string          `json:"import_id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Paths    [][]string      `json:"attribute_paths"` // never null: scripts compare it with []
	Old      json.RawMessage `json:"old,omitempty"`
	New      json.RawMessage `json:"new,omitempty"`
	File     string          `json:"-"`
	Source   *string         `json:"source_path"` // File, or null
	Line     int             `json:"line,omitempty"`
	Message  string          `json:"message"`
	Next     string          `json:"next,omitempty"`
	Subject  *subject        `json:"subject"`

	path     string
	old, new value.Value
	change   bool // the run edits the code for it
}

func (i item) address() string {
	if i.Address == nil {
		return ""
	}
	return *i.Address
}

// key names a decision the way Refused does.
func key(address, typ, importID, path string) [3]string {
	if importID != "" {
		return [3]string{"new", typ, importID}
	}
	return [3]string{"managed", address, path}
}

// items returns every entry in a fixed order.
func (r Report) items() []item {
	refused, held := map[[3]string]bool{}, map[string]bool{}
	for _, f := range r.Refused {
		refused[key(f.Address, f.Type, f.ImportID, f.Path)] = true
		held[f.Address] = true
	}
	decided := map[[3]string]merge.Decision{}
	var out []item
	for _, d := range r.Decisions {
		k := key(d.Address, d.Type, d.ImportID, d.Path)
		decided[k] = d
		if refused[k] {
			continue // the refusal's item replaces it
		}
		if d.Kind == merge.Capture && held[d.Address] {
			d.Kind, d.Reason = merge.Info, merge.Held
		}
		i := r.item(d.Address, d.Type, d.ImportID, d.Path, d.Reason)
		i.values(d.Old, d.New)
		i.word(d, r.verb())
		out = append(out, i)
	}
	for _, f := range r.Refused {
		d := decided[key(f.Address, f.Type, f.ImportID, f.Path)]
		i := r.item(f.Address, cmp.Or(f.Type, d.Type), f.ImportID, f.Path, cmp.Or(f.Reason, EditRefused))
		i.values(d.Old, d.New)
		if f.File != "" {
			i.File, i.Line = f.File, f.Line
		}
		i.Severity, i.Message = blocking, f.Why
		switch {
		case i.Reason == ImportRefused:
			i.Next = r.afterRefusal(i.Type)
		case d.Kind == merge.Delete:
			i.Next = "Fix what the message says, then run again. If it should not be deleted, recreate it in UniFi."
		default:
			i.Next = "Make the code match UniFi by hand, or change it back in UniFi, then run again."
		}
		out = append(out, i)
	}
	for _, v := range r.Variables {
		i := r.item(v.Address, "", "", v.Path, VariableNeeded)
		i.Severity = blocking
		i.Message = "The new object needs a secret, which the code reads from var." + v.Name + "."
		i.Next = "Set TF_VAR_" + v.Name + " to the secret before you run tofu plan or apply."
		out = append(out, i)
	}
	for typ, why := range r.Unread {
		i := r.item("", typ, "", "", ListingFailed)
		i.Severity = blocking
		i.Message = "UniFi failed to list this type, so new and deleted objects were not looked for (" + why + ")."
		i.Next = "Run again. If it repeats, look for that request in the server.log of UniFi Network."
		if p, _ := policy.For(typ); r.Command == Generate && p.Adoption == policy.ByGenerate {
			i.Next = "Undo this run's changes and generate again, or write its resource and import blocks by hand."
		} else if r.Command == Generate {
			i.Next = "Run ubitofu reconcile. If it repeats, look for that request in the server.log of UniFi Network."
		}
		out = append(out, i)
	}
	slices.SortFunc(out, func(a, b item) int {
		if c := cmp.Or(cmp.Compare(a.address(), b.address()), cmp.Compare(a.Type, b.Type),
			cmp.Compare(a.ImportID, b.ImportID), cmp.Compare(a.path, b.path), cmp.Compare(a.Reason, b.Reason)); c != 0 {
			return c
		}
		x, _ := json.Marshal(a) // strings, numbers and valid JSON always encode
		y, _ := json.Marshal(b)
		return bytes.Compare(x, y)
	})
	return out
}

// afterRefusal says how to get a refused object into the code. Generate does
// not run twice, and reconcile never adds the types only generate writes.
func (r Report) afterRefusal(typ string) string {
	const start = "It was not added. Fix what the message says, "
	if r.Command != Generate {
		return start + "or write its resource block by hand, then run again."
	}
	if p, _ := policy.For(typ); p.Adoption == policy.ByGenerate {
		return start + "then undo this run's changes and generate again, or write its resource and import blocks by hand."
	}
	return start + "then run ubitofu reconcile, or write its resource block by hand."
}

func (r Report) item(address, typ, importID, path, reason string) item {
	i := item{Reason: reason, Type: typ, ImportID: importID, path: path, Paths: [][]string{}}
	if path != "" {
		i.Paths = append(i.Paths, segments(path))
	}
	if address == "" && typ != "" {
		i.Subject = &subject{"resource", typ}
	}
	if address != "" {
		i.Address = &address
		o := r.Objects[address]
		i.File, i.Line = o.File, o.Line
		if name, ok := o.Name.Cty(); ok && !name.IsNull() && name.Type() == cty.String {
			i.Name = name.AsString()
		}
	}
	return i
}

// values sets old and new, unless the decision has neither.
func (i *item) values(was, now value.Value) {
	i.old, i.new = was, now
	if was.Kind() == value.KindUnknown && now.Kind() == value.KindUnknown {
		return
	}
	i.Old, _ = was.MarshalJSON()
	i.New, _ = now.MarshalJSON()
}

// segments splits a path such as port_override[index=3].tags["a.b"].
func segments(path string) []string {
	var out []string
	for path != "" {
		if path[0] != '[' {
			path = strings.TrimPrefix(path, ".")
			end := strings.IndexAny(path, ".[")
			if end < 0 {
				end = len(path)
			}
			out, path = append(out, path[:end]), path[end:]
			continue
		}
		end, quoted := 1, false
		for ; end < len(path) && (quoted || path[end] != ']'); end++ {
			switch path[end] {
			case '"':
				quoted = !quoted
			case '\\':
				end++
			}
		}
		end = min(end, len(path))
		inner := path[1:end]
		var name string
		if json.Unmarshal([]byte(inner), &name) == nil {
			inner = name
		}
		out, path = append(out, inner), path[min(end+1, len(path)):]
	}
	return out
}

type document struct {
	Schema  string `json:"schema"`
	Version int    `json:"version"`
	Outcome struct {
		Command string `json:"command"`
		Changed bool   `json:"changed"`
		Blocked bool   `json:"blocked"`
		Summary string `json:"summary"`
		Items   []item `json:"items"`
		// Always empty, for scripts that expect the field.
		InputDigests []string `json:"input_digests"`
		Payload      struct {
			ChangedPaths []string `json:"changed_paths"`
		} `json:"payload"`
	} `json:"outcome"`
	NotCovered      []finding `json:"not_covered"`
	CoverageChanged bool      `json:"coverage_changed"`
	Error           string    `json:"error,omitempty"`
}

// subject names the resource type of an item that has no address.
type subject struct {
	Kind       string `json:"kind"`
	Identifier string `json:"identifier"`
}

type finding struct {
	Status string `json:"status"`
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Detail string `json:"detail"`
}

// findings returns what is not covered, sorted within each status.
func (r Report) findings() []finding {
	out := []finding{}
	for _, list := range []struct {
		status   string
		findings []coverage.Finding
	}{
		{"not_checked", r.NotCovered.NotChecked},
		{"gap", r.NotCovered.Gaps},
		{"not_served", r.NotCovered.NotServed},
		{"accepted", r.NotCovered.Accepted},
	} {
		from := len(out)
		for _, f := range list.findings {
			out = append(out, finding{list.status, f.Kind, f.Name, f.Detail})
		}
		slices.SortFunc(out[from:], func(a, b finding) int {
			return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Detail, b.Detail))
		})
	}
	return out
}

// JSON renders the machine output, with every item. It keeps every field the
// Python releases wrote, so the version stays 1.
func (r Report) JSON() ([]byte, error) {
	d := document{Schema: "dev.ubitofu.receipt", Version: 1}
	items := r.items()
	d.Outcome.Command = cmp.Or(r.Command, "reconcile")
	d.Outcome.Changed = r.Changed
	d.Outcome.Blocked = slices.ContainsFunc(items, func(i item) bool { return i.Severity == blocking })
	d.Outcome.Summary = r.summary(items)
	d.Outcome.Items = append([]item{}, items...)
	for i := range d.Outcome.Items {
		if d.Outcome.Items[i].File != "" {
			d.Outcome.Items[i].Source = &d.Outcome.Items[i].File
		}
	}
	d.Outcome.InputDigests = []string{}
	d.Outcome.Payload.ChangedPaths = append([]string{}, r.ChangedPaths...)
	slices.Sort(d.Outcome.Payload.ChangedPaths)
	d.NotCovered = r.findings()
	d.CoverageChanged = r.CoverageChanged
	if r.Err != nil {
		d.Error = r.Err.Error()
	}
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(d); err != nil {
		return nil, fmt.Errorf("encode report: %w", err)
	}
	return b.Bytes(), nil
}
