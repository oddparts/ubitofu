// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"maps"
	"slices"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/edit"
	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/module"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

// outdated reports how saved is not what the code and UniFi ask for now. Each
// write must be one the fresh plan makes too. An apply writes a changed object's
// other settings as well, so all that UniFi holds counts, but not what only the
// provider sets.
func outdated(m *module.Module, schema tofu.Schema, saved, now tofu.Plan) []merge.Decision {
	var out []merge.Decision
	for _, c := range saved.Changes {
		if !c.Applies {
			continue
		}
		fresh := change(now, c.Address)
		seen := map[string]bool{}
		say := func(at string) {
			if !seen[at] {
				out = append(out, merge.Decision{
					Kind: merge.Attention, Reason: merge.PlanStale, Address: c.Address, Type: c.Type, Path: at,
				})
			}
			seen[at] = true
		}
		same := slices.Equal(c.Actions, fresh.Actions) && c.ImportID == fresh.ImportID &&
			text(c.Live, "id") == text(fresh.Live, "id")
		if !same {
			say("")
		}
		var paths []cty.Path
		if strings.HasPrefix(c.Type, "unifi_") {
			paths = value.Diff(c.Live, fresh.Live)
		}
		if same {
			paths = append(paths, rewritten(m, saved, now, c, fresh)...)
		}
		for _, path := range paths {
			at, steps := "", []edit.Step(nil)
			for _, step := range path {
				if step, ok := step.(cty.GetAttrStep); ok {
					at, steps = merge.Member(at, step.Name), append(steps, edit.Step{Name: step.Name})
				}
			}
			if computed, _ := schemaAt(schema[c.Type], steps); !computed {
				say(at)
			}
		}
	}
	return out
}

// change is what a plan says of an address, or that it does not exist.
func change(p tofu.Plan, address string) tofu.Change {
	for _, c := range p.Changes {
		if c.Address == address {
			return c
		}
	}
	return tofu.Change{Address: address, Base: value.Null(), Desired: value.Null(), Live: value.Null()}
}

// rewritten returns where two plans would write different values. A name with
// the time of the plan in it differs in every plan, so it may differ by that.
func rewritten(m *module.Module, saved, now tofu.Plan, was, is tofu.Change) []cty.Path {
	same := func(a, b value.Value) (yes bool) {
		yes = true
		planned(nil, a, b, func(cty.Path, value.Value, value.Value) { yes = false })
		return yes
	}
	onlyTime := func(setting string, a, b value.Value) bool {
		x, xOK := a.Cty()
		y, yOK := b.Cty()
		if !xOK || !yOK || x.Type() != cty.String || y.Type() != cty.String || !module.SameButTime(x.AsString(), y.AsString()) {
			return false
		}
		reads, timed := m.Timed(was.Address, setting)
		return timed && !slices.ContainsFunc(reads, func(name string) bool {
			a, inSaved := source(saved, name)
			b, inNow := source(now, name)
			return !inSaved || !inNow || !same(a, b)
		})
	}
	var out []cty.Path
	planned(nil, was.Desired, is.Desired, func(at cty.Path, a, b value.Value) {
		if len(at) > 0 {
			if setting, ok := at[0].(cty.GetAttrStep); ok && onlyTime(setting.Name, a, b) {
				return
			}
		}
		out = append(out, at.Copy())
	})
	return out
}

// source is what a plan says of a variable, data source or resource. One with
// count or for_each is not found.
func source(p tofu.Plan, name string) (value.Value, bool) {
	if v, ok := strings.CutPrefix(name, "var."); ok {
		out, ok := p.Variables[v]
		return out, ok
	}
	if strings.HasPrefix(name, "data.") {
		out, ok := p.Data[name]
		return out, ok
	}
	i := slices.IndexFunc(p.Changes, func(c tofu.Change) bool { return c.Address == name })
	if i < 0 {
		return value.Value{}, false
	}
	return p.Changes[i].Desired, true
}

// planned visits where two planned values differ. Unlike value.Diff it takes a
// value that is known in only one of them for a difference.
func planned(at cty.Path, a, b value.Value, visit func(at cty.Path, a, b value.Value)) {
	switch {
	case a.Kind() == value.KindUnknown && b.Kind() == value.KindUnknown || value.Equal(a, b):
	case a.Kind() == value.KindObject && b.Kind() == value.KindObject:
		x, y := a.Members(), b.Members()
		names := slices.AppendSeq(slices.Collect(maps.Keys(x)), maps.Keys(y))
		slices.Sort(names)
		for _, name := range slices.Compact(names) {
			planned(append(at, cty.GetAttrStep{Name: name}), x[name], y[name], visit)
		}
	case a.Kind() == value.KindList && b.Kind() == value.KindList && len(a.Elements()) == len(b.Elements()):
		other := b.Elements()
		for i, element := range a.Elements() {
			planned(append(at, cty.IndexStep{Key: cty.NumberIntVal(int64(i))}), element, other[i], visit)
		}
	default:
		visit(at, a, b)
	}
}
