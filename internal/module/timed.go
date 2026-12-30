// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package module

import (
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// Bodies are every block that declares r, or nil if one is JSON.
func (r *Resource) Bodies() []*hclsyntax.Body {
	if r == nil || r.Block == nil {
		return nil
	}
	out := []*hclsyntax.Body{r.Block.Body}
	for _, f := range r.Overrides {
		if f.Body == nil {
			return nil
		}
		for _, b := range f.Body.Blocks {
			if b.Type == "resource" && len(b.Labels) == 2 && b.Labels[0]+"."+b.Labels[1] == r.Address {
				out = append(out, b.Body)
			}
		}
	}
	return out
}

// Timed reports whether a top-level setting of a resource contains the time of
// the plan, so that two plans of the same code differ there. reads names the
// variables, data sources and resources that its value also depends on.
func (m *Module) Timed(address, setting string) (reads []string, ok bool) {
	address, _, _ = strings.Cut(address, "[")
	bodies := m.Resources[address].Bodies()
	timed, readable := false, true
	locals, repeated := map[string]bool{}, false
	var visit func(hclsyntax.Node)
	use := func(t hcl.Traversal) {
		name := func(i int) string {
			if i < len(t) {
				if a, ok := t[i].(hcl.TraverseAttr); ok {
					return a.Name
				}
			}
			return ""
		}
		switch t.RootName() {
		case "path", "terraform":
		case "each", "count":
			for _, body := range bodies {
				for _, name := range []string{"for_each", "count"} {
					if a := body.Attributes[name]; a != nil && !repeated {
						visit(a.Expr)
					}
				}
			}
			repeated = true
		case "var":
			reads = append(reads, "var."+name(1))
		case "data":
			reads = append(reads, "data."+name(1)+"."+name(2))
		case "local":
			if locals[name(1)] {
				return
			}
			locals[name(1)] = true
			expr := m.local(name(1))
			if expr == nil {
				readable = false
				return
			}
			visit(expr)
		default:
			to := ResourceOf(t)
			if more, ok := m.Timed(to, name(2)); ok {
				timed, reads = true, append(reads, more...)
			} else if to != "" {
				reads = append(reads, to)
			}
		}
	}
	visit = func(n hclsyntax.Node) {
		_ = hclsyntax.VisitAll(n, func(n hclsyntax.Node) hcl.Diagnostics {
			switch n := n.(type) {
			case *hclsyntax.FunctionCallExpr:
				timed = timed || n.Name == "plantimestamp"
			case *hclsyntax.ScopeTraversalExpr:
				use(n.Traversal)
			}
			return nil
		})
	}
	for _, body := range bodies {
		if a := body.Attributes[setting]; a != nil {
			visit(a.Expr)
		}
		for _, b := range body.Blocks {
			if b.Type == setting || b.Type == "dynamic" && slices.Contains(b.Labels, setting) {
				visit(b.Body)
			}
		}
	}
	return reads, timed && readable
}

// local is the value of a local, or nil if no native file gives it.
func (m *Module) local(name string) hclsyntax.Expression {
	var out hclsyntax.Expression
	for _, f := range m.Files {
		if f.Body == nil {
			continue
		}
		for _, b := range f.Body.Blocks {
			// An override file may replace it, and comes last.
			if a := b.Body.Attributes[name]; b.Type == "locals" && a != nil && (out == nil || f.override) {
				out = a.Expr
			}
		}
	}
	return out
}

var digits = regexp.MustCompile(`\d+`)

// SameButTime reports whether two values of a Timed setting may differ only by
// when they were made: a date shows in the digits.
func SameButTime(a, b string) bool {
	return digits.ReplaceAllString(a, "0") == digits.ReplaceAllString(b, "0")
}
