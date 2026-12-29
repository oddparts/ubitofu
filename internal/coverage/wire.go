// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package coverage

import (
	"strings"

	tfjson "github.com/hashicorp/terraform-json"
)

// Attributes is every attribute of a resource schema by dotted path, and whether
// code can set it.
func Attributes(block *tfjson.SchemaBlock) map[string]bool {
	out := map[string]bool{}
	var walk func(string, map[string]*tfjson.SchemaAttribute)
	walk = func(prefix string, attributes map[string]*tfjson.SchemaAttribute) {
		for name, a := range attributes {
			out[prefix+name] = a.Optional || a.Required
			if a.AttributeNestedType != nil {
				walk(prefix+name+".", a.AttributeNestedType.Attributes)
			}
		}
	}
	var enter func(string, *tfjson.SchemaBlock)
	enter = func(prefix string, block *tfjson.SchemaBlock) {
		walk(prefix, block.Attributes)
		for name, nested := range block.NestedBlocks {
			out[prefix+name] = true
			enter(prefix+name+".", nested.Block)
		}
	}
	enter("", block)
	return out
}

// Provided is the record paths the installed provider can set and can only read.
// An attribute its schema lacks is neither, whatever a newer release maps.
func Provided(schema map[string]*tfjson.SchemaBlock) (set, readOnly Wire) {
	set, readOnly = Wire{}, Wire{}
	for typ, block := range schema {
		if !strings.HasPrefix(typ, "unifi_") {
			continue
		}
		// Listed even with no path, so a type ubitofu lacks is a gap.
		set[typ] = nil
		attributes := Attributes(block)
		for attribute, wire := range surfaceTable[typ] {
			settable, ok := attributes[attribute]
			switch {
			case !ok:
			case settable:
				set[typ] = append(set[typ], strings.Fields(wire)...)
			default:
				readOnly[typ] = append(readOnly[typ], strings.Fields(wire)...)
			}
		}
	}
	return set, readOnly
}
