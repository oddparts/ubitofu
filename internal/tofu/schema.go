// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package tofu

import (
	"encoding/json"
	"errors"
	"fmt"

	tfjson "github.com/hashicorp/terraform-json"
)

// Schema holds the schema of each managed resource type.
type Schema map[string]*tfjson.SchemaBlock

func decodeSchema(data []byte) (Schema, error) {
	var doc tfjson.ProviderSchemas
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, errors.New("tofu providers schema: unreadable JSON")
	}
	out := Schema{}
	for _, provider := range doc.Schemas {
		for name, resource := range provider.ResourceSchemas {
			if _, ok := out[name]; ok || resource.Block == nil {
				return nil, fmt.Errorf("tofu providers schema: resource type %q is declared twice or is empty", name)
			}
			out[name] = resource.Block
		}
	}
	return out, nil
}

// mask says which parts of an object are secret.
type mask struct {
	all   bool
	each  *mask // every element or member
	attrs map[string]*mask
}

// everything is shared, so it must never be added to.
var everything = &mask{all: true}

func (m *mask) attr(name string) *mask {
	if m.attrs == nil {
		m.attrs = map[string]*mask{}
	}
	if m.attrs[name] == nil {
		m.attrs[name] = &mask{}
	}
	return m.attrs[name]
}

// add merges a sensitivity mask from a plan. List positions are merged too,
// because a list or set need not keep its order from one side to the next.
func (m *mask) add(marks any) {
	switch marks := marks.(type) {
	case bool:
		m.all = m.all || marks
	case []any:
		if m.each == nil {
			m.each = &mask{}
		}
		for _, element := range marks {
			m.each.add(element)
		}
	case map[string]any:
		for name, member := range marks {
			m.attr(name).add(member)
		}
	}
}

func schemaMask(block *tfjson.SchemaBlock) *mask {
	m := &mask{attrs: attributeMasks(block.Attributes)}
	for name, nested := range block.NestedBlocks {
		m.attrs[name] = nestedMask(nested.NestingMode, schemaMask(nested.Block))
	}
	return m
}

func attributeMasks(attributes map[string]*tfjson.SchemaAttribute) map[string]*mask {
	out := map[string]*mask{}
	for name, a := range attributes {
		switch {
		case a.Sensitive || a.WriteOnly:
			out[name] = &mask{all: true}
		case a.AttributeNestedType != nil:
			inner := &mask{attrs: attributeMasks(a.AttributeNestedType.Attributes)}
			out[name] = nestedMask(a.AttributeNestedType.NestingMode, inner)
		default:
			out[name] = &mask{}
		}
	}
	return out
}

func nestedMask(mode tfjson.SchemaNestingMode, inner *mask) *mask {
	if mode == tfjson.SchemaNestingModeSingle || mode == tfjson.SchemaNestingModeGroup {
		return inner
	}
	return &mask{each: inner}
}

// masks are all the masks that apply at one place in an object.
type masks []*mask

func (m masks) all() bool {
	for _, one := range m {
		if one.all {
			return true
		}
	}
	return false
}

func (m masks) element() masks {
	var out masks
	if m.all() {
		out = masks{everything}
	}
	for _, one := range m {
		if one.each != nil {
			out = append(out, one.each)
		}
	}
	return out
}

func (m masks) member(name string) masks {
	out := m.element() // a map's keys are its elements
	for _, one := range m {
		if inner := one.attrs[name]; inner != nil {
			out = append(out, inner)
		}
	}
	return out
}
