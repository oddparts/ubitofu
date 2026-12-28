// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package value

import (
	"maps"
	"slices"

	"github.com/zclconf/go-cty/cty"
)

// Equal reports whether a and b are known to be the same. An Unknown equals
// nothing, not even another Unknown or Null.
func Equal(a, b Value) bool {
	if a.kind != b.kind {
		return false
	}
	switch a.kind {
	case KindNull:
		return true
	case KindScalar:
		return a.scalar.RawEquals(b.scalar)
	case KindList:
		return slices.EqualFunc(a.list, b.list, Equal)
	case KindObject:
		return maps.EqualFunc(a.members, b.members, Equal)
	case KindSecret:
		return a.digest == b.digest
	}
	return false
}

// Diff returns the paths where a and b are known to differ. An Unknown on either
// side is not a difference, so an empty result does not mean Equal.
func Diff(a, b Value) []cty.Path {
	return diff(nil, a, b)
}

func diff(at cty.Path, a, b Value) []cty.Path {
	switch {
	case a.kind == KindUnknown || b.kind == KindUnknown:
		return nil
	case a.kind == KindList && b.kind == KindList && len(a.list) == len(b.list):
		var out []cty.Path
		for i := range a.list {
			out = append(out, diff(append(at, cty.IndexStep{Key: cty.NumberIntVal(int64(i))}), a.list[i], b.list[i])...)
		}
		return out
	case a.kind == KindObject && b.kind == KindObject:
		names := slices.AppendSeq(slices.Collect(maps.Keys(a.members)), maps.Keys(b.members))
		slices.Sort(names)
		var out []cty.Path
		for _, name := range slices.Compact(names) {
			x, inA := a.members[name]
			y, inB := b.members[name]
			next := append(at, cty.GetAttrStep{Name: name})
			switch {
			case inA && inB:
				out = append(out, diff(next, x, y)...)
			// The missing side is Unknown here; a secret may be missing only because it was withheld.
			case !x.hidden() || !y.hidden():
				out = append(out, next.Copy())
			}
		}
		return out
	case Equal(a, b):
		return nil
	}
	return []cty.Path{at.Copy()}
}

func (v Value) hidden() bool { return v.kind == KindUnknown || v.kind == KindSecret }
