// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package coverage

import (
	"strings"

	tfjson "github.com/hashicorp/terraform-json"

	"oddparts.dev/terraform-provider-unifi/surface"
)

// ProviderVersion is the provider release the tests run.
const ProviderVersion = "0.119.0"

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
	mapped := map[string][]surface.Attribute{}
	for _, r := range surface.Resources {
		mapped[r.Type] = r.Attributes
	}
	for typ, block := range schema {
		if !strings.HasPrefix(typ, "unifi_") {
			continue
		}
		// Listed even with no path, so a type ubitofu lacks is a gap.
		set[typ] = nil
		attributes := Attributes(block)
		for _, a := range mapped[typ] {
			settable, ok := attributes[a.Path]
			// Another record's path says nothing about this type's records.
			if !ok || a.ProviderOnly || a.Endpoint != "" {
				continue
			}
			to := readOnly
			if settable {
				to = set
			}
			for _, wire := range a.Wire {
				if a.Section != "" {
					wire = a.Section + "." + wire
				}
				to[typ] = append(to[typ], wire)
			}
		}
	}
	return set, readOnly
}
