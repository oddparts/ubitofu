// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package edit

import (
	"cmp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// siblings collects, item by item, the tokens of everything beside a path's
// target. Items stay apart, so a comma lost between two of them shows.
type siblings struct {
	e      *Editor
	tokens hclsyntax.Tokens
	out    []string
}

func (w *siblings) keep(r hcl.Range) {
	var item []string
	i, _ := slices.BinarySearchFunc(w.tokens, r.Start.Byte, func(t hclsyntax.Token, at int) int {
		return cmp.Compare(t.Range.Start.Byte, at)
	})
	for ; i < len(w.tokens) && w.tokens[i].Range.Start.Byte < r.End.Byte; i++ {
		if t := w.tokens[i]; t.Type != hclsyntax.TokenNewline && t.Type != hclsyntax.TokenComment {
			item = append(item, string(t.Bytes))
		}
	}
	w.out = append(w.out, strings.Join(item, "\x00"))
}

// into marks where the target's container sits among its siblings.
func (w *siblings) into(walk func()) {
	w.out = append(w.out, "(")
	walk()
	w.out = append(w.out, ")")
}

func (w *siblings) body(body *hclsyntax.Body, path Path) {
	type node struct {
		r     hcl.Range
		name  string
		attr  *hclsyntax.Attribute
		block *hclsyntax.Block
	}
	var nodes []node
	for name, a := range body.Attributes {
		nodes = append(nodes, node{r: a.SrcRange, name: name, attr: a})
	}
	for _, b := range body.Blocks {
		nodes = append(nodes, node{r: b.Range(), name: b.Type, block: b})
	}
	slices.SortFunc(nodes, func(a, b node) int { return cmp.Compare(a.r.Start.Byte, b.r.Start.Byte) })
	step, rest := path[0], path[1:]
	for _, n := range nodes {
		switch {
		case n.name != step.Name:
			w.keep(n.r)
		case n.attr != nil:
			if len(rest) > 0 {
				w.into(func() { w.expr(n.attr.Expr, rest) })
			}
		case len(rest) == 0:
		case rest[0].Key == "":
			w.into(func() { w.body(n.block.Body, rest) })
		case !w.e.blockHasKey(n.block, rest[0]):
			w.keep(n.r)
		case len(rest) > 1:
			w.into(func() { w.body(n.block.Body, rest[1:]) })
		}
	}
}

func (w *siblings) expr(x hclsyntax.Expression, path Path) {
	step, rest := path[0], path[1:]
	down := func(target hclsyntax.Expression) {
		if len(rest) > 0 {
			w.into(func() { w.expr(target, rest) })
		}
	}
	switch x := x.(type) {
	case *hclsyntax.ObjectConsExpr:
		for _, item := range x.Items {
			if name, ok := keyOf(item.KeyExpr); ok && name == step.Name {
				down(item.ValueExpr)
			} else {
				w.keep(hcl.RangeBetween(item.KeyExpr.Range(), item.ValueExpr.Range()))
			}
		}
	case *hclsyntax.TupleConsExpr:
		for _, element := range x.Exprs {
			if step.Key != "" && w.e.elementHasKey(element, step) {
				down(element)
			} else {
				w.keep(element.Range())
			}
		}
	default:
		w.keep(x.Range())
	}
}

func (e *Editor) blockHasKey(b *hclsyntax.Block, step Step) bool {
	a := b.Body.Attributes[step.Key]
	if a == nil {
		return false
	}
	have, ok := e.eval(a.Expr)
	return ok && matches(have, step.Is, false)
}

func (e *Editor) elementHasKey(x hclsyntax.Expression, step Step) bool {
	have, ok := e.eval(x)
	return ok && !have.IsNull() && have.Type().IsObjectType() && have.Type().HasAttribute(step.Key) &&
		matches(have.GetAttr(step.Key), step.Is, false)
}
