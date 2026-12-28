// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package edit

import (
	"bytes"
	"maps"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/value"
)

// setter is one Set or Remove.
type setter struct {
	e       *Editor
	f       *file
	c       Change
	address string
	line    int
}

func (s *setter) refuse(why string) *Refusal {
	return &Refusal{s.f.name, s.line, "not changed: " + why}
}

// no is a refusal that leaves a person to make the change.
func (s *setter) no(why string) *Refusal {
	return s.refuse(why + ". Set it to " + s.c.New.String() + " by hand, or change it back in UniFi.")
}

func (s *setter) bug() *Refusal {
	return s.refuse("ubitofu's edit did not give the expected value. This is a bug; nothing was written for " + s.address + ".")
}

// target is where a path ends. All but line is nil for a setting that is not written.
type target struct {
	line   int
	expr   hclsyntax.Expression
	whole  hcl.Range // of the argument or object member that holds expr
	object *hclsyntax.ObjectConsExpr
	tuple  *hclsyntax.TupleConsExpr // holds expr as an element
	gone   bool                     // no element of tuple has the key
	block  *hclsyntax.Block

	// Where a missing setting would go.
	body  *hclsyntax.Body
	brace int // closing brace of the block around body
	after *hclsyntax.Block
}

func (s *setter) find(body *hclsyntax.Body, path Path) (target, *Refusal) {
	at := target{line: body.SrcRange.Start.Line, body: body}
	var blocks []*hclsyntax.Block
	for i, step := range path {
		last := i == len(path)-1
		switch {
		case blocks != nil && step.Key != "":
			var hit []*hclsyntax.Block
			for _, b := range blocks {
				if a := b.Body.Attributes[step.Key]; a != nil {
					have, ok := s.e.eval(a.Expr)
					if !ok {
						s.line = a.SrcRange.Start.Line
						return at, s.no(whyComputed)
					}
					if matches(have, step.Is, false) {
						hit = append(hit, b)
					}
				}
			}
			if len(hit) > 1 {
				return at, s.no("more than one block matches")
			}
			if len(hit) == 0 {
				if !last {
					return at, s.no("the block is not written in the code")
				}
				at.after = blocks[len(blocks)-1]
				return at, nil
			}
			blocks = hit
			at.line = hit[0].TypeRange.Start.Line
			if last {
				at.block = hit[0]
			}
		case at.expr != nil && step.Key != "":
			tuple, ok := at.expr.(*hclsyntax.TupleConsExpr)
			if !ok {
				return at, s.no(whyComputed)
			}
			var hit []hclsyntax.Expression
			for _, element := range tuple.Exprs {
				if s.e.elementHasKey(element, step) {
					hit = append(hit, element)
				}
			}
			if len(hit) == 0 && last {
				at.expr, at.object, at.gone = nil, nil, true
				return at, nil
			}
			if len(hit) != 1 {
				return at, s.no("the list does not have exactly one such element")
			}
			at.expr, at.object, at.tuple, at.line = hit[0], nil, tuple, hit[0].Range().Start.Line
		case at.expr != nil:
			object, ok := at.expr.(*hclsyntax.ObjectConsExpr)
			if !ok {
				return at, s.no(whyComputed)
			}
			at.expr, at.object, at.tuple, at.line = nil, object, nil, object.SrcRange.Start.Line
			for _, item := range object.Items {
				name, ok := keyOf(item.KeyExpr)
				if !ok {
					s.line = item.KeyExpr.Range().Start.Line
					return at, s.refuse("the object has a computed key.")
				}
				if name == step.Name {
					at.expr, at.line = item.ValueExpr, item.KeyExpr.Range().Start.Line
					at.whole = hcl.RangeBetween(item.KeyExpr.Range(), item.ValueExpr.Range())
				}
			}
			if at.expr == nil && !last {
				return at, s.no("the setting is not written in the code")
			}
		default:
			if blocks != nil {
				if len(blocks) != 1 || step.Key != "" {
					return at, s.no("the path does not pick one block")
				}
				at.body, at.brace = blocks[0].Body, blocks[0].CloseBraceRange.Start.Byte
				blocks = nil
			}
			if step.Name == "" {
				return at, s.no("the setting is not written in the code")
			}
			for _, b := range at.body.Blocks {
				if b.Type == "dynamic" && slices.Contains(b.Labels, step.Name) {
					s.line = b.TypeRange.Start.Line
					return at, s.refuse(step.Name + " blocks come from a dynamic block. Edit the collection it reads.")
				}
				if b.Type == step.Name {
					blocks = append(blocks, b)
				}
			}
			switch a := at.body.Attributes[step.Name]; {
			case a != nil:
				at.expr, at.whole, at.line = a.Expr, a.SrcRange, a.SrcRange.Start.Line
			case blocks != nil:
				at.line = blocks[0].TypeRange.Start.Line
				if last {
					if len(blocks) != 1 {
						return at, s.no("the path does not pick one block")
					}
					at.block = blocks[0]
				}
			case !last && path[i+1].Key == "":
				return at, s.no("the setting is not written in the code")
			case !last:
				// A key under a name that is not written adds a block.
				if i+2 != len(path) {
					return at, s.no("the block is not written in the code")
				}
				return at, nil
			}
		}
	}
	return at, nil
}

// drop removes the argument, object member or list element at the end of a path.
func (s *setter) drop(at target) ([]patch, *Refusal) {
	var items []hcl.Range
	var i int
	switch {
	case at.object != nil:
		for j, item := range at.object.Items {
			items = append(items, hcl.RangeBetween(item.KeyExpr.Range(), item.ValueExpr.Range()))
			if item.ValueExpr == at.expr {
				i = j
			}
		}
		return s.splice(at.object.SrcRange, items, []int{i}, nil, nil, false)
	case at.tuple != nil:
		for j, element := range at.tuple.Exprs {
			items = append(items, element.Range())
			if element == at.expr {
				i = j
			}
		}
		return s.splice(at.tuple.SrcRange, items, []int{i}, nil, nil, true)
	}
	return []patch{s.f.cut(at.whole)}, nil
}

// add writes a setting that the code does not mention.
func (s *setter) add(at target, last Step, want value.Value) ([]patch, *Refusal) {
	v, no := s.cty(want)
	if no != nil {
		return nil, no
	}
	name := last.Name
	if at.object != nil {
		return s.object(at.object, map[string]cty.Value{name: v}, nil, nil)
	}
	f := s.f
	brace := at.brace
	if brace == 0 {
		brace = s.e.m.Resources[s.address].Block.CloseBraceRange.Start.Byte
	}
	indent := f.indent(brace) + "  "
	var text string
	if last.Key == "" {
		text = indent + keyText(name) + " = " + f.render(v, indent) + f.eol
	} else {
		if v.IsNull() || !v.Type().IsObjectType() {
			return nil, s.no("a new block needs an object")
		}
		name = s.c.Path[len(s.c.Path)-2].Name
		members := v.AsValueMap()
		names := slices.Sorted(maps.Keys(members))
		if i := slices.Index(names, last.Key); i > 0 {
			names = slices.Insert(slices.Delete(names, i, i+1), 0, last.Key)
		}
		text = indent + name + " {" + f.eol
		for _, n := range names {
			if m := members[n]; !m.IsNull() {
				if !hclsyntax.ValidIdentifier(n) {
					return nil, s.no("a new block has a name that is not an argument")
				}
				text += indent + "  " + n + " = " + f.render(m, indent+"  ") + f.eol
			}
		}
		text += indent + "}" + f.eol
	}
	pos := f.lineStart(brace)
	if at.after != nil {
		pos = f.nextLine(at.after.CloseBraceRange.End.Byte)
		text = f.eol + text
	} else if len(bytes.TrimSpace(f.source[pos:brace])) != 0 {
		// The closing brace shares its line with something.
		pos, text = brace, f.eol+text
	}
	return []patch{{pos, pos, text}}, nil
}

func (s *setter) cty(want value.Value) (cty.Value, *Refusal) {
	v, ok := want.Cty()
	switch {
	case ok:
		return v, nil
	case want.Kind() == value.KindUnknown:
		return v, s.refuse("the new value is not known.")
	}
	return v, s.no("ubitofu does not write secrets into code")
}

// expr rewrites x to give want, keeping the text of whatever does not change.
func (s *setter) expr(x hclsyntax.Expression, want value.Value) ([]patch, *Refusal) {
	s.line = x.Range().Start.Line
	have, ok := s.e.eval(x)
	if !ok {
		return nil, s.no(whyComputed)
	}
	if matches(have, want, s.c.Unordered) {
		return nil, nil
	}
	r := x.Range()
	switch x := x.(type) {
	case *hclsyntax.ObjectConsExpr:
		if want.Kind() == value.KindObject {
			return s.members(x, want.Members())
		}
	case *hclsyntax.TupleConsExpr:
		if want.Kind() == value.KindList {
			return s.elements(x, want.Elements())
		}
	case *hclsyntax.LiteralValueExpr:
	case *hclsyntax.UnaryOpExpr:
		if _, ok := x.Val.(*hclsyntax.LiteralValueExpr); !ok {
			return nil, s.no(whyComputed)
		}
	case *hclsyntax.TemplateExpr:
		if slices.ContainsFunc(x.Parts, func(p hclsyntax.Expression) bool {
			_, ok := p.(*hclsyntax.LiteralValueExpr)
			return !ok
		}) {
			return nil, s.no("the string contains ${...}")
		}
		if bytes.HasPrefix(s.f.source[r.Start.Byte:r.End.Byte], []byte("<<")) {
			return s.heredoc(r, want)
		}
	case *hclsyntax.TemplateWrapExpr, *hclsyntax.TemplateJoinExpr:
		return nil, s.no("the string contains ${...}")
	case *hclsyntax.ScopeTraversalExpr:
		text, no := s.reference(x.Traversal, want)
		if no != nil {
			return nil, no
		}
		return []patch{{r.Start.Byte, r.End.Byte, text}}, nil
	default:
		return nil, s.no(whyComputed)
	}
	v, no := s.cty(want)
	if no != nil {
		return nil, no
	}
	return []patch{{r.Start.Byte, r.End.Byte, s.f.render(v, s.f.indent(r.Start.Byte))}}, nil
}

// reference replaces a use of one object with a use of the one that now has the
// value, preferring a resource, then a data source, then the value itself.
func (s *setter) reference(t hcl.Traversal, want value.Value) (string, *Refusal) {
	n := 1 // index of the object's name in t
	if t.RootName() == "data" {
		n = 2
	}
	if len(t) <= n+1 {
		return "", s.no(whyComputed)
	}
	typ := t.RootName()
	if a, ok := t[1].(hcl.TraverseAttr); ok && n == 2 {
		typ = a.Name
	}
	var resources, data []string
	for address := range s.e.m.Resources {
		// Reading itself would be a cycle.
		if name, ok := strings.CutPrefix(address, typ+"."); ok && address != s.address {
			resources = append(resources, name)
		}
	}
	for _, f := range s.e.m.Files {
		if f.Body == nil {
			continue
		}
		for _, b := range f.Body.Blocks {
			if b.Type == "data" && len(b.Labels) == 2 && b.Labels[0] == typ {
				data = append(data, b.Labels[1])
			}
		}
	}
	// A local name, a variable or a path is not an object.
	if resources == nil && data == nil {
		return "", s.no(whyComputed)
	}
	suffix := string(s.f.source[t[n].SourceRange().End.Byte:t.SourceRange().End.Byte])
	for _, tier := range []struct {
		root  hcl.Traversal
		names []string
		text  string
	}{
		{hcl.Traversal{hcl.TraverseRoot{Name: typ}}, resources, typ + "."},
		{hcl.Traversal{hcl.TraverseRoot{Name: "data"}, hcl.TraverseAttr{Name: typ}}, data, "data." + typ + "."},
	} {
		var hits []string
		for _, name := range tier.names {
			other := append(append(slices.Clone(tier.root), hcl.TraverseAttr{Name: name}), t[n+1:]...)
			v, diags := other.TraverseAbs(s.e.ctx)
			if !diags.HasErrors() && !v.ContainsMarked() && v.IsWhollyKnown() && matches(v, want, s.c.Unordered) {
				hits = append(hits, name)
			}
		}
		if len(hits) == 1 {
			return tier.text + hits[0] + suffix, nil
		}
	}
	v, no := s.cty(want)
	if no != nil {
		return "", no
	}
	return s.f.render(v, s.f.indent(t.SourceRange().Start.Byte)), nil
}

func keyOf(x hclsyntax.Expression) (string, bool) {
	if k, ok := x.(*hclsyntax.ObjectConsKeyExpr); ok {
		if word := hcl.ExprAsKeyword(k.Wrapped); word != "" && !k.ForceNonLiteral {
			return word, true
		}
		x = k.Wrapped
	}
	switch x := x.(type) {
	case *hclsyntax.LiteralValueExpr:
	case *hclsyntax.TemplateExpr:
		if !x.IsStringLiteral() {
			return "", false
		}
	default:
		return "", false
	}
	v, diags := x.Value(nil)
	if diags.HasErrors() || v.IsNull() || v.Type() != cty.String {
		return "", false
	}
	return v.AsString(), true
}

func (s *setter) members(x *hclsyntax.ObjectConsExpr, want map[string]value.Value) ([]patch, *Refusal) {
	var patches []patch
	var drop []int
	seen := map[string]bool{}
	for i, item := range x.Items {
		name, ok := keyOf(item.KeyExpr)
		if !ok {
			s.line = item.KeyExpr.Range().Start.Line
			return nil, s.refuse("the object has a computed key.")
		}
		seen[name] = true
		if member(want, name).Kind() == value.KindNull {
			drop = append(drop, i)
			continue
		}
		sub, no := s.expr(item.ValueExpr, want[name])
		if no != nil {
			return nil, no
		}
		patches = append(patches, sub...)
	}
	add := map[string]cty.Value{}
	for name, v := range want {
		if !seen[name] && v.Kind() != value.KindNull {
			c, no := s.cty(v)
			if no != nil {
				return nil, no
			}
			add[name] = c
		}
	}
	if len(drop) == 0 && len(add) == 0 {
		return patches, nil
	}
	return s.object(x, add, drop, patches)
}

// object drops and adds members of an object. inner holds changes to the kept ones.
func (s *setter) object(x *hclsyntax.ObjectConsExpr, add map[string]cty.Value, drop []int, inner []patch) ([]patch, *Refusal) {
	items := make([]hcl.Range, len(x.Items))
	for i, item := range x.Items {
		items[i] = hcl.RangeBetween(item.KeyExpr.Range(), item.ValueExpr.Range())
	}
	var added []element
	indent := s.f.indent(x.SrcRange.Start.Byte) + "  "
	if len(items) > 0 {
		indent = s.f.indent(items[len(items)-1].Start.Byte)
	}
	for _, name := range slices.Sorted(maps.Keys(add)) {
		added = append(added, element{before: len(items), text: keyText(name) + " = " + s.f.render(add[name], indent)})
	}
	return s.splice(x.SrcRange, items, drop, added, inner, false)
}

func (s *setter) elements(x *hclsyntax.TupleConsExpr, want []value.Value) ([]patch, *Refusal) {
	have := make([]cty.Value, len(x.Exprs))
	items := make([]hcl.Range, len(x.Exprs))
	for i, el := range x.Exprs {
		v, ok := s.e.eval(el)
		if !ok {
			return nil, s.no(whyComputed)
		}
		have[i], items[i] = v, el.Range()
	}
	kept := pair(have, want, s.c.Unordered) // index in want to index in have
	used := map[int]bool{}
	for _, i := range kept {
		used[i] = true
	}
	var drop []int
	for i := range x.Exprs {
		if !used[i] {
			drop = append(drop, i)
		}
	}
	indent := s.f.indent(x.SrcRange.Start.Byte) + "  "
	if len(items) > 0 {
		indent = s.f.indent(items[len(items)-1].Start.Byte)
	}
	var added []element
	before := len(items)
	for j := len(want) - 1; j >= 0; j-- {
		if i, ok := kept[j]; ok {
			if !s.c.Unordered {
				before = i
			}
			continue
		}
		next := element{before: before}
		// An element that only moved keeps its text and comment.
		if i := slices.IndexFunc(drop, func(i int) bool { return matches(have[i], want[j], s.c.Unordered) }); i >= 0 {
			r := items[drop[i]]
			next.text = string(s.f.source[r.Start.Byte:r.End.Byte])
			_, _, next.comment = s.f.after(r.End.Byte)
		} else {
			v, no := s.cty(want[j])
			if no != nil {
				return nil, no
			}
			next.text = s.f.render(v, indent)
		}
		added = slices.Insert(added, 0, next)
	}
	return s.splice(x.SrcRange, items, drop, added, nil, true)
}

func (s *setter) splice(r hcl.Range, items []hcl.Range, drop []int, add []element, inner []patch, list bool) ([]patch, *Refusal) {
	patches, ok := s.f.splice(r, items, drop, add, inner, list)
	if !ok {
		return nil, s.no(whyLayout)
	}
	return patches, nil
}

// pair matches wanted elements to present ones. An ordered list keeps its
// longest common subsequence.
func pair(have []cty.Value, want []value.Value, unordered bool) map[int]int {
	kept := map[int]int{}
	if unordered {
		used := map[int]bool{}
		for j, w := range want {
			for i, h := range have {
				if !used[i] && matches(h, w, true) {
					kept[j], used[i] = i, true
					break
				}
			}
		}
		return kept
	}
	length := make([][]int, len(have)+1)
	for i := range length {
		length[i] = make([]int, len(want)+1)
	}
	for i := len(have) - 1; i >= 0; i-- {
		for j := len(want) - 1; j >= 0; j-- {
			length[i][j] = max(length[i+1][j], length[i][j+1])
			if matches(have[i], want[j], false) {
				length[i][j] = max(length[i][j], length[i+1][j+1]+1)
			}
		}
	}
	for i, j := 0, 0; i < len(have) && j < len(want); {
		switch {
		case matches(have[i], want[j], false) && length[i][j] == length[i+1][j+1]+1:
			kept[j] = i
			i, j = i+1, j+1
		case length[i+1][j] >= length[i][j+1]:
			i++
		default:
			j++
		}
	}
	return kept
}

// heredoc keeps the marker and indent. Text without a final newline cannot be a
// heredoc, so it becomes a quoted string.
func (s *setter) heredoc(r hcl.Range, want value.Value) ([]patch, *Refusal) {
	v, no := s.cty(want)
	if no != nil {
		return nil, no
	}
	raw := string(s.f.source[r.Start.Byte:r.End.Byte])
	ending := raw[len(strings.TrimRight(raw, "\r\n")):]
	quoted := []patch{{r.Start.Byte, r.End.Byte, s.f.render(v, s.f.indent(r.Start.Byte)) + ending}}
	if v.IsNull() || v.Type() != cty.String || !strings.HasSuffix(v.AsString(), "\n") {
		return quoted, nil
	}
	head, _, _ := strings.Cut(raw, "\n")
	tag := strings.TrimSpace(strings.TrimLeft(head, "<-"))
	lines := strings.Split(strings.TrimRight(raw, "\r\n"), "\n")
	closing := lines[len(lines)-1]
	indent := ""
	if strings.HasPrefix(head, "<<-") {
		indent = closing[:len(closing)-len(strings.TrimLeft(closing, " \t"))] + "  "
	}
	var b strings.Builder
	b.WriteString(head + "\n")
	for _, line := range strings.SplitAfter(strings.TrimSuffix(v.AsString(), "\n"), "\n") {
		if strings.TrimSpace(line) == tag {
			return nil, s.refuse("the new text contains the heredoc marker " + tag + ".")
		}
		if strings.TrimSpace(line) != "" {
			b.WriteString(indent)
		}
		b.WriteString(strings.ReplaceAll(strings.ReplaceAll(line, "${", "$${"), "%{", "%%{"))
	}
	// The value's last newline is the one that ends its last line.
	b.WriteString("\n" + closing + ending)
	// Indent stripping can eat the text's own leading space.
	x, diags := hclsyntax.ParseExpression([]byte(b.String()+"\n"), "", hcl.InitialPos)
	if !diags.HasErrors() {
		if got, ok := s.e.eval(x); ok && matches(got, want, false) {
			return []patch{{r.Start.Byte, r.End.Byte, b.String()}}, nil
		}
	}
	return quoted, nil
}

func keyText(name string) string {
	if hclsyntax.ValidIdentifier(name) {
		return name
	}
	return string(hclwrite.TokensForValue(cty.StringVal(name)).Bytes())
}

// render writes a value, with later lines indented and null members left out.
func (f *file) render(v cty.Value, indent string) string {
	text := string(hclwrite.TokensForValue(prune(v)).Bytes())
	return strings.ReplaceAll(text, "\n", f.eol+indent)
}

func prune(v cty.Value) cty.Value {
	switch {
	case v.IsNull():
	case v.Type().IsObjectType() || v.Type().IsMapType():
		members := map[string]cty.Value{}
		for name, m := range v.AsValueMap() {
			if !m.IsNull() {
				members[name] = prune(m)
			}
		}
		return cty.ObjectVal(members)
	case v.CanIterateElements():
		var elements []cty.Value
		for _, el := range v.AsValueSlice() {
			elements = append(elements, prune(el))
		}
		return cty.TupleVal(elements)
	}
	return v
}
