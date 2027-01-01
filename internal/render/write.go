// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package render

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	tfjson "github.com/hashicorp/terraform-json"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/policy"
	"oddparts.dev/ubitofu/internal/value"
)

// writer renders one object. Its errors name settings and never quote a value.
type writer struct {
	r        *resource
	secrets  map[string]bool
	links    *linker // nil writes every id as it is
	vars     *variables
	declare  []Variable
	withheld []Withheld
}

// place is where a setting is: path as the schema names it, at with the element
// picked, and name as a variable name spells it.
type place struct {
	path, at, name string
}

func (p place) child(name string) place {
	join := func(a, sep string) string {
		if a == "" {
			return name
		}
		return a + sep + name
	}
	return place{join(p.path, "."), join(p.at, "."), join(p.name, "_")}
}

func (p place) key(key string) place {
	p.at += "[" + key + "]"
	p.name += "_" + slug(key)
	return p
}

func (p place) index(i int) place {
	p.at += "[" + strconv.Itoa(i) + "]"
	p.name += "_" + strconv.Itoa(i)
	return p
}

func write(in Input, r *resource, links *linker, vars *variables) (*writer, error) {
	w := &writer{r: r, secrets: in.Secrets[r.Type], links: links, vars: vars}
	r.block = hclwrite.NewBlock("resource", []string{r.Type, r.label})
	written, err := w.block(r.block.Body(), in.Schema[r.Type], r.Read, place{})
	r.written = written
	return w, err
}

// block fills a resource or nested block and returns what it wrote as literals.
func (w *writer) block(body *hclwrite.Body, s *tfjson.SchemaBlock, v value.Value, at place) (value.Value, error) {
	members := v.Members()
	attributes := s.Attributes
	if at.path == "" {
		attributes = maps.Clone(attributes)
		delete(attributes, "id") // the import sets it
	}
	set, written, err := w.attributes(attributes, members, at)
	if err != nil {
		return value.Value{}, err
	}
	for _, a := range set {
		body.SetAttributeRaw(a.name, a.tokens)
	}
	for _, name := range slices.Sorted(maps.Keys(s.NestedBlocks)) {
		nested, have, here := s.NestedBlocks[name], members[name], at.child(name)
		add := func(labels []string, element value.Value, here place) (value.Value, error) {
			if element.Kind() != value.KindObject {
				return value.Value{}, fmt.Errorf("the %s block is not known", here.at)
			}
			return w.block(body.AppendNewBlock(name, labels).Body(), nested.Block, element, here)
		}
		if _, ok := members[name]; !ok || have.Kind() == value.KindNull {
			continue
		}
		switch nested.NestingMode {
		case tfjson.SchemaNestingModeList, tfjson.SchemaNestingModeSet:
			if have.Kind() != value.KindList {
				return value.Value{}, fmt.Errorf("the %s blocks are not known", here.at)
			}
			var all []value.Value
			for i, element := range have.Elements() {
				got, err := add(nil, element, here.index(i))
				if err != nil {
					return value.Value{}, err
				}
				all = append(all, got)
			}
			written[name] = value.List(all...)
		case tfjson.SchemaNestingModeMap:
			if have.Kind() != value.KindObject {
				return value.Value{}, fmt.Errorf("the %s blocks are not known", here.at)
			}
			all := map[string]value.Value{}
			for _, key := range slices.Sorted(maps.Keys(have.Members())) {
				got, err := add([]string{key}, have.Members()[key], here.key(key))
				if err != nil {
					return value.Value{}, err
				}
				all[key] = got
			}
			written[name] = value.Object(all)
		default:
			got, err := add(nil, have, here)
			if err != nil {
				return value.Value{}, err
			}
			written[name] = got
		}
	}
	return value.Object(written), nil
}

type argument struct {
	name   string
	tokens hclwrite.Tokens
}

// attributes renders the arguments of a block or of a nested attribute object.
func (w *writer) attributes(schema map[string]*tfjson.SchemaAttribute, members map[string]value.Value, at place) ([]argument, map[string]value.Value, error) {
	args := map[string]hclwrite.Tokens{}
	written := map[string]value.Value{}
	for _, name := range slices.Sorted(maps.Keys(schema)) {
		a, here := schema[name], at.child(name)
		// Computed only, or write-only, which no read returns.
		if a.WriteOnly && !a.Required || a.Computed && !a.Optional && !a.Required {
			continue
		}
		have, ok := members[name]
		if !ok {
			have = value.Null()
		}
		secret := a.Sensitive || w.secrets[here.path] || have.Kind() == value.KindSecret
		if secret {
			have = value.Secret(have) // a plain value the plan did not mask is hidden too
		}
		// The provider keeps an optional and computed setting the code leaves out.
		keeps := a.Computed && !a.Required
		switch {
		case have.Kind() == value.KindSecret && keeps:
		case have.Kind() == value.KindSecret, secret && a.Required:
			if a.AttributeType != cty.String {
				return nil, nil, fmt.Errorf("%s is a secret that a variable cannot hold", here.at)
			}
			// A write-only form keeps the secret out of the state.
			if wo := schema[name+"_wo"]; wo != nil && wo.WriteOnly && !a.Required {
				args[name+"_wo"] = w.variable(here)
				if schema[name+"_wo_version"] != nil {
					args[name+"_wo_version"] = hclwrite.TokensForValue(cty.NumberIntVal(1))
				}
			} else {
				args[name] = w.variable(here)
			}
		case have.Kind() == value.KindNull:
			if a.Required {
				return nil, nil, fmt.Errorf("%s is required and the provider read no value", here.at)
			}
		case have.Kind() == value.KindUnknown:
			if !secret && !keeps {
				return nil, nil, fmt.Errorf("%s is not known", here.at)
			}
			if secret && a.AttributeType == cty.String {
				w.withhold(here)
			}
		case keeps && empty(have):
		default:
			var tokens hclwrite.Tokens
			var got value.Value
			var err error
			if a.AttributeNestedType != nil {
				tokens, got, err = w.nested(a.AttributeNestedType, have, here, keeps)
			} else {
				// An optional and computed value with a hidden part is left to the provider.
				if _, whole := have.Cty(); !whole && keeps {
					continue
				}
				tokens, got, err = w.value(a.AttributeType, have, here, strengthOf(w.r.Type, a, here))
			}
			if err != nil {
				return nil, nil, err
			}
			if tokens != nil {
				args[name], written[name] = tokens, got
			}
		}
	}
	out := make([]argument, 0, len(args))
	for _, name := range slices.Sorted(maps.Keys(args)) {
		out = append(out, argument{name, args[name]})
	}
	return out, written, nil
}

func empty(v value.Value) bool {
	s, isText := v.Text()
	switch v.Kind() {
	case value.KindList:
		return len(v.Elements()) == 0
	case value.KindObject:
		return len(v.Members()) == 0
	}
	return isText && s == ""
}

func strengthOf(typ string, a *tfjson.SchemaAttribute, at place) int {
	p, _ := policy.For(typ)
	top, _, _ := strings.Cut(at.path, ".")
	switch {
	case slices.Contains(p.Backlinks, top):
		return holdBacklink
	case a.Required:
		return holdRequired
	case a.Computed:
		return holdOptionalComputed
	}
	return holdOptional
}

func (w *writer) variable(at place) hclwrite.Tokens {
	short := strings.TrimPrefix(w.r.Type, "unifi_")
	base := short + "_" + w.r.label + "_" + at.name
	if w.r.Type == "unifi_wlan" && at.path == "passphrase" {
		base = "wlan_" + w.r.label + "_psk" // the name existing modules use
	}
	name := w.vars.name(base)
	w.declare = append(w.declare, Variable{name, w.r.address, at.at})
	return hclwrite.TokensForTraversal(hcl.Traversal{hcl.TraverseRoot{Name: "var"}, hcl.TraverseAttr{Name: name}})
}

func (w *writer) withhold(at place) {
	w.withheld = append(w.withheld, Withheld{w.r.address, w.r.Type, at.at})
}

// nested renders an attribute whose members have their own schema. Nil tokens
// leave it out.
func (w *writer) nested(s *tfjson.SchemaNestedAttributeType, v value.Value, at place, keeps bool) (hclwrite.Tokens, value.Value, error) {
	object := func(v value.Value, at place) (hclwrite.Tokens, value.Value, int, error) {
		if v.Kind() == value.KindNull {
			return hclwrite.TokensForValue(cty.NullVal(cty.DynamicPseudoType)), v, 0, nil
		}
		if v.Kind() != value.KindObject {
			return nil, v, 0, fmt.Errorf("%s is not known", at.at)
		}
		set, written, err := w.attributes(s.Attributes, v.Members(), at)
		attrs := make([]hclwrite.ObjectAttrTokens, len(set))
		for i, a := range set {
			attrs[i] = hclwrite.ObjectAttrTokens{Name: keyTokens(a.name), Value: a.tokens}
		}
		return hclwrite.TokensForObject(attrs), value.Object(written), len(attrs), err
	}
	switch s.NestingMode {
	case tfjson.SchemaNestingModeList, tfjson.SchemaNestingModeSet:
		if v.Kind() != value.KindList {
			return nil, v, fmt.Errorf("%s is not known", at.at)
		}
		var tokens []hclwrite.Tokens
		var written []value.Value
		for i, element := range v.Elements() {
			t, got, _, err := object(element, at.index(i))
			if err != nil {
				return nil, v, err
			}
			tokens, written = append(tokens, t), append(written, got)
		}
		return hclwrite.TokensForTuple(tokens), value.List(written...), nil
	case tfjson.SchemaNestingModeMap:
		if v.Kind() != value.KindObject {
			return nil, v, fmt.Errorf("%s is not known", at.at)
		}
		var attrs []hclwrite.ObjectAttrTokens
		written := map[string]value.Value{}
		for _, key := range slices.Sorted(maps.Keys(v.Members())) {
			t, got, _, err := object(v.Members()[key], at.key(key))
			if err != nil {
				return nil, v, err
			}
			attrs, written[key] = append(attrs, hclwrite.ObjectAttrTokens{Name: keyTokens(key), Value: t}), got
		}
		return hclwrite.TokensForObject(attrs), value.Object(written), nil
	}
	tokens, written, n, err := object(v, at)
	if n == 0 && keeps {
		tokens = nil
	}
	return tokens, written, err
}

// value renders a value of a plain type. An object type needs every member, so
// those without a value are written as null.
func (w *writer) value(t cty.Type, v value.Value, at place, strength int) (hclwrite.Tokens, value.Value, error) {
	if w.secrets[at.path] {
		if v = value.Secret(v); v.Kind() == value.KindUnknown && t == cty.String {
			w.withhold(at)
			v = value.Null()
		}
	}
	switch v.Kind() {
	case value.KindNull:
		return hclwrite.TokensForValue(cty.NullVal(cty.DynamicPseudoType)), v, nil
	case value.KindSecret:
		if t != cty.String {
			return nil, v, fmt.Errorf("%s is a secret that a variable cannot hold", at.at)
		}
		return w.variable(at), value.Unknown(), nil
	case value.KindScalar:
		if s, ok := v.Text(); ok && w.links != nil && !freeText(at.path) {
			if address, ok := w.links.resolve(w.r.address, s, strength); ok {
				if tokens, ok := referenceTokens(address); ok {
					return tokens, v, nil
				}
			}
		}
		c, _ := v.Cty()
		return hclwrite.TokensForValue(c), v, nil
	case value.KindList:
		var tokens []hclwrite.Tokens
		var written []value.Value
		for i, element := range v.Elements() {
			var of cty.Type
			switch {
			case t.IsListType() || t.IsSetType():
				of = t.ElementType()
			case t.IsTupleType() && i < len(t.TupleElementTypes()):
				of = t.TupleElementType(i)
			default:
				of = cty.DynamicPseudoType
			}
			tok, got, err := w.value(of, element, at.index(i), strength)
			if err != nil {
				return nil, v, err
			}
			tokens, written = append(tokens, tok), append(written, got)
		}
		return hclwrite.TokensForTuple(tokens), value.List(written...), nil
	case value.KindObject:
		members := v.Members()
		names := slices.Collect(maps.Keys(members))
		if t.IsObjectType() {
			names = slices.AppendSeq(names, maps.Keys(t.AttributeTypes()))
		}
		slices.Sort(names)
		var attrs []hclwrite.ObjectAttrTokens
		written := map[string]value.Value{}
		for _, name := range slices.Compact(names) {
			member, ok := members[name]
			if !ok {
				member = value.Null()
			}
			of, here := cty.DynamicPseudoType, at.key(name)
			switch {
			case t.IsMapType():
				of = t.ElementType()
			case t.IsObjectType():
				here = at.child(name)
				if t.HasAttribute(name) {
					of = t.AttributeType(name)
				}
			}
			tok, got, err := w.value(of, member, here, strength)
			if err != nil {
				return nil, v, err
			}
			attrs, written[name] = append(attrs, hclwrite.ObjectAttrTokens{Name: keyTokens(name), Value: tok}), got
		}
		return hclwrite.TokensForObject(attrs), value.Object(written), nil
	}
	return nil, v, errors.New(at.at + " is not known")
}

// freeText settings may quote an id without depending on the object.
func freeText(path string) bool {
	last := path[strings.LastIndexByte(path, '.')+1:]
	return last == "name" || last == "note" || last == "description"
}

// keyTokens writes an object key. HCL reads a bare "for" or "null" otherwise.
func keyTokens(key string) hclwrite.Tokens {
	if hclsyntax.ValidIdentifier(key) && key != "for" && key != "null" {
		return hclwrite.TokensForIdentifier(key)
	}
	return hclwrite.TokensForValue(cty.StringVal(key))
}
