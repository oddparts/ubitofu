// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package render

import (
	"cmp"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/value"
)

// Controller object ids. Names, MACs and site keys never look like one.
var objectID = regexp.MustCompile(`^([0-9a-f]{24}|[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12})$`)

// How firmly a reference is held, weakest first: the weakest of a cycle stays literal.
const (
	holdBacklink = iota
	holdOptionalComputed
	holdOptional
	holdRequired
)

type edge struct{ from, to string }

// linker says which ids are written as references.
type linker struct {
	resources map[string]map[string]bool // id to the addresses that have it
	data      map[string]map[string]bool
	wanted    map[edge]int // between new resources, with its strength
	added     map[string]bool
	cut       map[edge]bool
}

func newLinker(in Input) *linker {
	l := &linker{
		resources: map[string]map[string]bool{}, data: map[string]map[string]bool{},
		wanted: map[edge]int{}, added: map[string]bool{}, cut: map[edge]bool{},
	}
	declared := map[string]bool{}
	for _, f := range in.Module.Files {
		if f.Body == nil {
			continue
		}
		for _, b := range f.Body.Blocks {
			if b.Type == "data" && len(b.Labels) == 2 {
				declared["data."+b.Labels[0]+"."+b.Labels[1]] = true
			}
		}
	}
	for _, k := range in.Known {
		switch {
		case !objectID.MatchString(k.ID):
		case strings.HasPrefix(k.Address, "data."):
			if declared[bare(k.Address)] {
				claim(l.data, k.ID, k.Address)
			}
		case in.Module.Resources[bare(k.Address)] != nil:
			claim(l.resources, k.ID, k.Address)
		}
	}
	return l
}

func claim(into map[string]map[string]bool, id, address string) {
	if into[id] == nil {
		into[id] = map[string]bool{}
	}
	into[id][address] = true
}

// add makes a new resource a target.
func (l *linker) add(address string, id value.Value) {
	l.added[address] = true
	if s, ok := text(id); ok && objectID.MatchString(s) {
		claim(l.resources, s, address)
	}
}

func text(v value.Value) (string, bool) {
	c, ok := v.Cty()
	if !ok || v.Kind() != value.KindScalar || c.Type() != cty.String {
		return "", false
	}
	return c.AsString(), true
}

// target is the one resource with the id, else the one data source.
func (l *linker) target(from, id string) (string, bool) {
	among := l.resources[id]
	if len(among) == 0 {
		among = l.data[id]
	}
	for address := range among {
		return address, len(among) == 1 && address != from
	}
	return "", false
}

// resolve is the address to refer to, noting what the reference depends on.
func (l *linker) resolve(from, id string, strength int) (string, bool) {
	to, ok := l.target(from, id)
	if !ok || l.cut[edge{from, to}] {
		return "", false
	}
	if l.added[to] {
		l.wanted[edge{from, to}] = max(l.wanted[edge{from, to}], strength)
	}
	return to, true
}

// breakCycles keeps references strongest first and cuts each that would close a
// cycle. Existing code cannot refer to a new resource, so only new ones form one.
func (l *linker) breakCycles() {
	edges := slices.SortedFunc(maps.Keys(l.wanted), func(a, b edge) int {
		return cmp.Or(cmp.Compare(l.wanted[b], l.wanted[a]), cmp.Compare(a.from, b.from), cmp.Compare(a.to, b.to))
	})
	next := map[string][]string{}
	for _, e := range edges {
		seen := map[string]bool{}
		for stack := []string{e.to}; len(stack) > 0 && !l.cut[e]; {
			at := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if at == e.from {
				l.cut[e] = true
			} else if !seen[at] {
				seen[at] = true
				stack = append(stack, next[at]...)
			}
		}
		if !l.cut[e] {
			next[e.from] = append(next[e.from], e.to)
		}
	}
}
