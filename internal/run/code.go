// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	tfjson "github.com/hashicorp/terraform-json"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/edit"
	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/module"
	"oddparts.dev/ubitofu/internal/policy"
	"oddparts.dev/ubitofu/internal/report"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

// code is the module as written, read with the plan's values.
type code struct {
	m       *module.Module
	schema  tofu.Schema
	eval    *hcl.EvalContext
	changes map[string]tofu.Change
	inputs  map[string]value.Value     // variables
	omitted map[string]map[string]bool // by address, then path
	steps   map[string]map[string][]edit.Step
}

func newCode(m *module.Module, schema tofu.Schema, plan tofu.Plan) *code {
	c := &code{
		m: m, schema: schema, changes: map[string]tofu.Change{}, inputs: plan.Variables,
		omitted: map[string]map[string]bool{}, steps: map[string]map[string][]edit.Step{},
	}
	tree := node{}
	for _, change := range plan.Changes {
		c.changes[change.Address] = change
		tree.put(change.Address, change.Desired)
	}
	for address, v := range plan.Data {
		tree.put(address, v)
	}
	variables := map[string]cty.Value{}
	for name, v := range plan.Variables {
		variables[name] = known(v)
	}
	roots := map[string]cty.Value{"var": cty.ObjectVal(variables)}
	for name, child := range tree {
		if n, ok := child.(node); ok {
			roots[name] = n.value()
		}
	}
	c.eval = &hcl.EvalContext{Variables: roots}
	return c
}

// node is a level of the addresses: type, name and any instance key. Its
// children are nodes or values.
type node map[string]any

func (n node) put(address string, v value.Value) {
	t, diags := hclsyntax.ParseTraversalAbs([]byte(address), "", hcl.InitialPos)
	if diags.HasErrors() {
		return
	}
	var names []string
	for _, step := range t {
		switch step := step.(type) {
		case hcl.TraverseRoot:
			names = append(names, step.Name)
		case hcl.TraverseAttr:
			names = append(names, step.Name)
		case hcl.TraverseIndex:
			// A count index becomes a member name, which [0] also reads.
			if step.Key.Type() == cty.String {
				names = append(names, step.Key.AsString())
			} else {
				names = append(names, step.Key.AsBigFloat().String())
			}
		}
	}
	// Code in the root module cannot read inside a child module.
	if len(names) < 2 || names[0] == "module" {
		return
	}
	for _, name := range names[:len(names)-1] {
		next, ok := n[name].(node)
		if !ok {
			next = node{}
			n[name] = next
		}
		n = next
	}
	n[names[len(names)-1]] = v
}

func (n node) value() cty.Value {
	out := map[string]cty.Value{}
	for name, child := range n {
		switch child := child.(type) {
		case node:
			out[name] = child.value()
		case value.Value:
			out[name] = known(child)
		}
	}
	return cty.ObjectVal(out)
}

// known is v for evaluation, with secrets as unknowns so no expression yields one.
func known(v value.Value) cty.Value {
	switch v.Kind() {
	case value.KindObject:
		members := map[string]cty.Value{}
		for name, m := range v.Members() {
			members[name] = known(m)
		}
		return cty.ObjectVal(members)
	case value.KindList:
		var elements []cty.Value
		for _, e := range v.Elements() {
			elements = append(elements, known(e))
		}
		return cty.TupleVal(elements)
	}
	if out, ok := v.Cty(); ok {
		return out
	}
	return cty.DynamicVal
}

// resource is the declaration of an address in the root module, or nil.
func (c *code) resource(address string) *module.Resource {
	name, _, _ := strings.Cut(address, "[")
	return c.m.Resources[name]
}

// settings returns which of an object's settings the code does not write and
// which are in ignore_changes, by the paths merge uses.
func (c *code) settings(change tofu.Change, keys map[string]string) (omitted, ignored map[string]bool) {
	omitted, ignored = map[string]bool{}, map[string]bool{}
	steps := map[string][]edit.Step{}
	declared := c.resource(change.Address).Bodies()
	for _, side := range []value.Value{change.Base, change.Desired, change.Live} {
		walk(side, "", "", nil, keys, func(path string, at []edit.Step, _ value.Value) {
			steps[path] = at
			// What cannot be read counts as written: the edit then says why not.
			computed, _ := schemaAt(c.schema[change.Type], at)
			if computed || declared != nil && !slices.ContainsFunc(declared, func(b *hclsyntax.Body) bool { return c.written(b, at) }) {
				omitted[path] = true
			}
		})
	}
	c.omitted[change.Address], c.steps[change.Address] = omitted, steps
	for _, body := range declared {
		ignore(body, ignored)
	}
	return omitted, ignored
}

// unresolved finds the lists merge compares whole in which the code gives a value
// only an apply knows, and not the provider or a withheld secret.
func (c *code) unresolved(change tofu.Change, keys map[string]string) map[string]bool {
	out := map[string]bool{}
	var given func(v value.Value, at []string) bool
	given = func(v value.Value, at []string) bool {
		if v.Kind() == value.KindUnknown {
			a := tofu.Attribute(c.schema[change.Type], at)
			return a == nil || !a.Computed && !a.Sensitive
		}
		for name, m := range v.Members() {
			if given(m, append(slices.Clone(at), name)) {
				return true
			}
		}
		return slices.ContainsFunc(v.Elements(), func(e value.Value) bool { return given(e, at) })
	}
	walk(change.Desired, "", "", nil, keys, func(path string, steps []edit.Step, v value.Value) {
		var at []string
		for _, step := range steps {
			if step.Key == "" {
				at = append(at, step.Name)
			}
		}
		if v.Kind() == value.KindList && keys[strings.Join(at, ".")] == "" && given(v, at) {
			out[path] = true
		}
	})
	return out
}

// unproven finds the secrets that a pending import would write from a write-only
// setting, which no plan shows, and whose variable does not hold UniFi's.
func (c *code) unproven(change tofu.Change, keys map[string]string) map[string]bool {
	if !change.Importing {
		return nil
	}
	held := map[string]value.Value{}
	walk(change.Live, "", "", nil, keys, func(path string, _ []edit.Step, v value.Value) { held[path] = v })
	out := map[string]bool{}
	declared := c.resource(change.Address).Bodies()
	walk(change.Desired, "", "", nil, keys, func(path string, at []edit.Step, v value.Value) {
		if at[len(at)-1].Key != "" {
			return
		}
		at = slices.Clone(at)
		at[len(at)-1].Name += "_wo"
		if !c.writeOnly(change.Type, at) {
			return
		}
		// JSON does not tell whether the code gives it.
		if declared == nil && v.Kind() == value.KindUnknown && held[path].Kind() == value.KindSecret {
			out[path] = true
		}
		for _, body := range declared {
			if c.written(body, at) && !value.Equal(c.input(body, at), held[path]) {
				out[path] = true
			}
		}
	})
	return out
}

func (c *code) writeOnly(typ string, at []edit.Step) bool {
	var names []string
	for _, step := range at {
		if step.Key == "" {
			names = append(names, step.Name)
		}
	}
	a := tofu.Attribute(c.schema[typ], names)
	return a != nil && a.WriteOnly
}

// input is the secret in the variable that a setting reads, or Unknown if the
// setting is anything but one variable.
func (c *code) input(body *hclsyntax.Body, at []edit.Step) value.Value {
	a := body.Attributes[at[0].Name]
	if a == nil {
		return value.Unknown()
	}
	expr := a.Expr
	for _, step := range at[1:] {
		object, ok := expr.(*hclsyntax.ObjectConsExpr)
		if !ok || step.Key != "" {
			return value.Unknown()
		}
		if expr, ok = member(object, step.Name); !ok || expr == nil {
			return value.Unknown()
		}
	}
	t, diags := hcl.AbsTraversalForExpr(expr)
	if diags.HasErrors() || len(t) != 2 || t.RootName() != "var" {
		return value.Unknown()
	}
	name, _ := t[1].(hcl.TraverseAttr)
	return value.Secret(c.inputs[name.Name])
}

// walk visits every setting below v that merge could name.
func walk(v value.Value, path, attr string, at []edit.Step, keys map[string]string, visit func(string, []edit.Step, value.Value)) {
	switch v.Kind() {
	case value.KindObject:
		for name, member := range v.Members() {
			next := merge.Member(path, name)
			steps := append(slices.Clone(at), edit.Step{Name: name})
			visit(next, steps, member)
			walk(member, next, strings.TrimPrefix(merge.Member(attr, name), "."), steps, keys, visit)
		}
	case value.KindList:
		key := keys[attr]
		if key == "" {
			return
		}
		for _, element := range v.Elements() {
			is := element.Members()[key]
			if is.Kind() != value.KindScalar {
				continue
			}
			next := merge.Element(path, key, element)
			steps := append(slices.Clone(at), edit.Step{Key: key, Is: is})
			visit(next, steps, element)
			walk(element, next, attr, steps, keys, visit)
		}
	}
}

// written reports whether a resource block gives the setting at path.
func (c *code) written(body *hclsyntax.Body, path []edit.Step) bool {
	var blocks []*hclsyntax.Block
	var expr hclsyntax.Expression
	for _, step := range path {
		switch {
		case expr != nil && step.Key != "":
			tuple, ok := expr.(*hclsyntax.TupleConsExpr)
			if !ok {
				return true
			}
			expr = nil
			for _, element := range tuple.Exprs {
				object, ok := element.(*hclsyntax.ObjectConsExpr)
				if !ok {
					return true
				}
				key, ok := member(object, step.Key)
				if !ok || key != nil && c.is(key, step.Is) {
					expr = element
				}
			}
			if expr == nil {
				return false
			}
		case expr != nil:
			object, ok := expr.(*hclsyntax.ObjectConsExpr)
			if !ok {
				return true
			}
			if expr, ok = member(object, step.Name); !ok {
				return true
			}
			if expr == nil {
				return false
			}
		case step.Key != "":
			i := slices.IndexFunc(blocks, func(b *hclsyntax.Block) bool {
				a := b.Body.Attributes[step.Key]
				return a != nil && c.is(a.Expr, step.Is)
			})
			if i < 0 {
				return false
			}
			body, blocks = blocks[i].Body, nil
		default:
			if blocks != nil {
				if len(blocks) != 1 {
					return true
				}
				body, blocks = blocks[0].Body, nil
			}
			if a := body.Attributes[step.Name]; a != nil {
				expr = a.Expr
				continue
			}
			for _, b := range body.Blocks {
				if b.Type == "dynamic" && slices.Contains(b.Labels, step.Name) {
					return true
				}
				if b.Type == step.Name {
					blocks = append(blocks, b)
				}
			}
			if blocks == nil {
				return false
			}
		}
	}
	return true
}

// member is the value expression of an object member, nil if there is none. It
// reports false if a computed key leaves that open.
func member(object *hclsyntax.ObjectConsExpr, name string) (hclsyntax.Expression, bool) {
	for _, item := range object.Items {
		key, diags := item.KeyExpr.Value(nil)
		if diags.HasErrors() || key.IsNull() || key.Type() != cty.String {
			return nil, false
		}
		if key.AsString() == name {
			return item.ValueExpr, true
		}
	}
	return nil, true
}

// is reports whether an element's key expression may give want.
func (c *code) is(expr hclsyntax.Expression, want value.Value) bool {
	got, diags := expr.Value(c.eval)
	return diags.HasErrors() || !got.IsWhollyKnown() || got.ContainsMarked() || value.Equal(value.FromCty(got), want)
}

// ignore adds the paths of a resource's ignore_changes; "" is all of them.
func ignore(body *hclsyntax.Body, into map[string]bool) {
	for _, block := range body.Blocks {
		if block.Type != "lifecycle" {
			continue
		}
		a := block.Body.Attributes["ignore_changes"]
		if a == nil {
			continue
		}
		tuple, ok := a.Expr.(*hclsyntax.TupleConsExpr)
		if !ok {
			into[""] = true // the keyword all, or something unreadable
			continue
		}
		for _, element := range tuple.Exprs {
			into[ignoredPath(element)] = true
		}
	}
}

func ignoredPath(expr hclsyntax.Expression) string {
	traversal, diags := hcl.RelTraversalForExpr(expr)
	if diags.HasErrors() {
		return ""
	}
	path := ""
	for _, step := range traversal {
		switch step := step.(type) {
		case hcl.TraverseAttr:
			path = merge.Member(path, step.Name)
		case hcl.TraverseIndex:
			if step.Key.Type() != cty.String {
				return path // a position names no element key: ignore the collection
			}
			path = merge.Member(path, step.Key.AsString())
		}
	}
	return path
}

// schemaAt says whether only the provider sets the setting at path or one above
// it, and whether the setting is a set.
func schemaAt(block *tfjson.SchemaBlock, path []edit.Step) (computed, set bool) {
	if block == nil {
		return false, false
	}
	attributes, blocks := block.Attributes, block.NestedBlocks
	for _, step := range path {
		if step.Key != "" {
			continue
		}
		set = false
		if a := attributes[step.Name]; a != nil {
			computed = computed || a.Computed && !a.Optional && !a.Required
			set = a.AttributeType.IsSetType()
			if nested := a.AttributeNestedType; nested != nil {
				set = nested.NestingMode == tfjson.SchemaNestingModeSet
				attributes, blocks = nested.Attributes, nil
				continue
			}
		} else if b := blocks[step.Name]; b != nil && b.Block != nil {
			set = b.NestingMode == tfjson.SchemaNestingModeSet
			attributes, blocks = b.Block.Attributes, b.Block.NestedBlocks
			continue
		}
		attributes, blocks = nil, nil
	}
	return computed, set
}

// dropProviderOnly forgets what only the provider sets, such as statistics: it
// is not a setting a person changed, and code that wrote it would be rejected.
func (c *code) dropProviderOnly(result *merge.Result) {
	only := func(address, path string) bool {
		computed, _ := schemaAt(c.schema[c.changes[address].Type], c.steps[address][path])
		return computed
	}
	result.Decisions = slices.DeleteFunc(result.Decisions, func(d merge.Decision) bool {
		return (d.Kind == merge.Info || d.Kind == merge.Capture) && only(d.Address, d.Path)
	})
	result.Records = slices.DeleteFunc(result.Records, func(r merge.Record) bool { return only(r.Address, r.Path) })
}

// edit makes every capture and deletion. An object with a refused change gets
// none of them: the editor has no undo, so the rest is done again without it.
func (c *code) edit(decisions []merge.Decision) (*edit.Editor, []report.Refused) {
	var refused []report.Refused
	held := map[string]bool{}
	var editor *edit.Editor
	for again := true; again; {
		editor, again = edit.New(c.m, c.eval), false
		var now []string
		for _, d := range decisions {
			if d.Kind != merge.Capture || held[d.Address] {
				continue
			}
			if no := c.capture(editor, d); no != nil {
				refused = append(refused, report.Refused{Address: d.Address, Path: d.Path, Refusal: *no})
				now, again = append(now, d.Address), true
			}
		}
		for _, address := range now {
			held[address] = true
		}
	}
	var deletions []string
	for _, d := range decisions {
		if d.Kind == merge.Delete {
			deletions = append(deletions, d.Address)
		}
	}
	no := editor.DeleteResource(deletions...)
	for _, address := range deletions {
		if no[address] != nil {
			refused = append(refused, report.Refused{Address: address, Refusal: *no[address]})
		}
	}
	return editor, refused
}

func (c *code) capture(editor *edit.Editor, d merge.Decision) *edit.Refusal {
	path := c.steps[d.Address][d.Path]
	if len(path) == 0 {
		return &edit.Refusal{Why: "not changed: ubitofu cannot find this setting in the plan."}
	}
	omitted := c.omitted[d.Address][d.Path]
	_, unordered := schemaAt(c.schema[c.changes[d.Address].Type], path)
	change := edit.Change{Path: path, Unordered: unordered, Old: value.Null()}
	if !omitted {
		change.Old = c.asWritten(d.Old, d.Address, d.Path, path)
	}
	switch {
	case d.New.Kind() != value.KindNull:
		change.New = c.toWrite(d.New, d.Old, d.Address, d.Path, path)
		return editor.Set(d.Address, change)
	case omitted:
		// Nothing to remove, and apply would still undo UniFi's change.
		refusal := &edit.Refusal{Why: "not changed: UniFi cleared a value the code does not write."}
		if r := c.resource(d.Address); r != nil {
			refusal.File, refusal.Line = r.File.Name, r.Range.Start.Line
		}
		return refusal
	}
	return editor.Remove(d.Address, change)
}

// asWritten is the code's value of a whole object or element without the
// members the code leaves out or cannot set, which the editor would not find.
func (c *code) asWritten(v value.Value, address, path string, at []edit.Step) value.Value {
	block := c.schema[c.changes[address].Type]
	return c.trim(v, address, path, at, func(member string, steps []edit.Step, _ value.Value) bool {
		computed, _ := schemaAt(block, steps)
		return !computed && !c.omitted[address][member]
	})
}

// toWrite is UniFi's value without what the code must not gain: what only the
// provider sets, and unchanged members the code leaves out.
func (c *code) toWrite(v, was value.Value, address, path string, at []edit.Step) value.Value {
	old := map[string]value.Value{}
	c.trim(was, address, path, at, func(member string, _ []edit.Step, m value.Value) bool {
		old[member] = m
		return true
	})
	block := c.schema[c.changes[address].Type]
	return c.trim(v, address, path, at, func(member string, steps []edit.Step, m value.Value) bool {
		if computed, _ := schemaAt(block, steps); computed {
			return false
		}
		before, ok := old[member]
		if !ok {
			before = value.Null()
		}
		return !c.omitted[address][member] || len(value.Diff(before, m)) > 0
	})
}

// trim rebuilds v with the object members that keep accepts.
func (c *code) trim(v value.Value, address, path string, at []edit.Step,
	keep func(path string, at []edit.Step, v value.Value) bool,
) value.Value {
	switch v.Kind() {
	case value.KindObject:
		out := map[string]value.Value{}
		for name, m := range v.Members() {
			next := merge.Member(path, name)
			steps := append(slices.Clone(at), edit.Step{Name: name})
			if keep(next, steps, m) {
				out[name] = c.trim(m, address, next, steps, keep)
			}
		}
		return value.Object(out)
	case value.KindList:
		key := c.elementKey(address, at)
		elements := v.Elements()
		for i, element := range elements {
			next, steps := path, at
			if key != "" {
				next = merge.Element(path, key, element)
				steps = append(slices.Clone(at), edit.Step{Key: key, Is: element.Members()[key]})
			}
			elements[i] = c.trim(element, address, next, steps, keep)
		}
		return value.List(elements...)
	}
	return v
}

// elementKey is the member that names an element of the collection at a path.
func (c *code) elementKey(address string, at []edit.Step) string {
	var names []string
	for _, step := range at {
		if step.Key == "" {
			names = append(names, step.Name)
		}
	}
	p, _ := policy.For(c.changes[address].Type)
	return p.ElementKeys[strings.Join(names, ".")]
}
