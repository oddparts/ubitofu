// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"strings"

	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/edit"
	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

// outdated reports what UniFi holds differently now from when saved was made, in
// the objects saved changes. An apply writes a changed object's other settings
// too, so each of them counts, but not what only the provider sets.
func outdated(schema tofu.Schema, saved, now tofu.Plan) []merge.Decision {
	live := map[string]value.Value{}
	for _, c := range now.Changes {
		live[c.Address] = c.Live
	}
	var out []merge.Decision
	for _, c := range saved.Changes {
		if !strings.HasPrefix(c.Type, "unifi_") || !c.Applies {
			continue
		}
		is, ok := live[c.Address]
		if !ok {
			is = value.Null()
		}
		seen := map[string]bool{}
		for _, path := range value.Diff(c.Live, is) {
			at, steps := "", []edit.Step(nil)
			for _, step := range path {
				if step, ok := step.(cty.GetAttrStep); ok {
					at, steps = merge.Member(at, step.Name), append(steps, edit.Step{Name: step.Name})
				}
			}
			if computed, _ := schemaAt(schema[c.Type], steps); computed || seen[at] {
				continue
			}
			seen[at] = true
			out = append(out, merge.Decision{
				Kind: merge.Attention, Reason: merge.PlanStale, Address: c.Address, Type: c.Type, Path: at,
			})
		}
	}
	return out
}
