// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package edit changes a module's files by splicing bytes, so that everything
// outside a change keeps its text. It writes nothing to disk.
package edit

import (
	"bytes"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/module"
	"oddparts.dev/ubitofu/internal/value"
)

// Refusal is a change that was not made. It never quotes the source or an old value.
type Refusal struct {
	File string // empty when no line is to blame
	Line int
	Why  string
}

func (r *Refusal) Error() string {
	if r.File == "" {
		return r.Why
	}
	return fmt.Sprintf("%s:%d: %s", r.File, r.Line, r.Why)
}

// Step is one step of a Path. It has either a Name or a Key.
type Step struct {
	Name string // an argument, nested block type or object member
	// Key and Is pick one block or list element by one of its own settings.
	Key string
	Is  value.Value
}

// Path leads from a resource block to one setting.
type Path []Step

// Change is one setting to rewrite or remove.
type Change struct {
	Path     Path
	Old, New value.Value // Remove ignores New
	// Unordered compares lists as sets: elements keep their place, new ones go last.
	Unordered bool
}

// Editor collects changes to one module. Every change is located in the files as
// module.Load read them, so earlier changes never move the ranges of later ones.
// A change that would overlap an accepted one is refused; a refused change
// leaves no trace. Files returns the result.
type Editor struct {
	m     *module.Module
	ctx   *hcl.EvalContext
	files map[string]*file
}

// New returns an Editor for m. ctx holds the resource, data and var values that
// expressions in the module may read.
func New(m *module.Module, ctx *hcl.EvalContext) *Editor {
	e := &Editor{m: m, ctx: ctx, files: map[string]*file{}}
	for _, f := range m.Files {
		e.files[f.Name] = newFile(f.Name, f.Source, f.Body)
	}
	return e
}

// Files returns the new content of every file that changed or was created. A
// file that tofu fmt would not have changed before stays that way.
func (e *Editor) Files() map[string][]byte {
	out := map[string][]byte{}
	for name, f := range e.files {
		if len(f.patches) > 0 || len(f.appended) > 0 {
			out[name] = f.output(f.patches)
		}
	}
	return out
}

// Set makes the setting at c.Path give c.New, if the code now gives c.Old. A
// missing argument counts as null and is added; a Key that no block matches adds
// a block.
func (e *Editor) Set(address string, c Change) *Refusal {
	r, f, no := e.resource(address, c)
	if no != nil {
		return no
	}
	s := &setter{e: e, f: f, c: c, address: address}
	at, no := s.find(r.Block.Body, c.Path)
	if no != nil {
		return no
	}
	s.line = at.line
	var patches []patch
	switch {
	case at.expr != nil:
		have, ok := e.eval(at.expr)
		if !ok {
			return s.no(whyComputed)
		}
		if !matches(have, c.Old, c.Unordered) {
			return s.no("the code does not give the expected old value")
		}
		patches, no = s.expr(at.expr, c.New)
	case at.block != nil:
		return s.no("a whole block cannot be set")
	case c.Old.Kind() != value.KindNull:
		return s.no("the setting is not written in the code")
	case at.gone:
		return s.no("the list does not have exactly one such element")
	case c.New.Kind() == value.KindNull:
		return nil
	default:
		patches, no = s.add(at, c.Path[len(c.Path)-1], c.New)
	}
	if no != nil {
		return no
	}
	return e.commit(map[*file][]patch{f: patches}, e.around(address, c.Path), func(out map[*file]*hclsyntax.Body) bool {
		body := resourceBody(out[f], address)
		if body == nil {
			return false
		}
		got, no := s.find(body, c.Path)
		switch {
		case no != nil:
			return false
		case got.expr != nil:
			have, ok := e.eval(got.expr)
			return ok && matches(have, c.New, c.Unordered)
		case got.block != nil:
			return e.blockMatches(got.block, c.New, c.Unordered)
		}
		return false
	}, s.bug())
}

// Remove deletes the argument, object member or block at c.Path, with the
// comment on its line, if the code now gives c.Old.
func (e *Editor) Remove(address string, c Change) *Refusal {
	r, f, no := e.resource(address, c)
	if no != nil {
		return no
	}
	s := &setter{e: e, f: f, c: c, address: address}
	at, no := s.find(r.Block.Body, c.Path)
	if no != nil {
		return no
	}
	s.line = at.line
	var patches []patch
	switch {
	case at.block != nil:
		if !e.blockMatches(at.block, c.Old, c.Unordered) {
			return s.no("the code does not give the expected old value")
		}
		patches = []patch{f.cutBlock(at.block, false)}
	case at.expr != nil:
		if have, ok := e.eval(at.expr); !ok || !matches(have, c.Old, c.Unordered) {
			return s.no("the code does not give the expected old value")
		}
		patches, no = s.drop(at)
		if no != nil {
			return no
		}
	default:
		return s.no("the setting is not written in the code")
	}
	return e.commit(map[*file][]patch{f: patches}, e.around(address, c.Path), func(out map[*file]*hclsyntax.Body) bool {
		body := resourceBody(out[f], address)
		if body == nil {
			return false
		}
		got, no := s.find(body, c.Path)
		return no == nil && got.expr == nil && got.block == nil
	}, s.bug())
}

// DeleteResource removes resources, their comments and their import blocks.
// Pass every deletion of the run at once: uses inside them do not count. Call it
// after Set and Remove, so that uses they drop do not count either.
// The refusals are by address.
func (e *Editor) DeleteResource(addresses ...string) map[string]*Refusal {
	refused := map[string]*Refusal{}
	doomed := map[string]map[*file][]patch{}
	for _, address := range addresses {
		patches, no := e.deletion(address)
		if no != nil {
			refused[address] = no
			continue
		}
		doomed[address] = patches
	}
	current := map[*file]*hclsyntax.Body{}
	for _, f := range e.files {
		if f.body != nil || f.source == nil {
			current[f], _ = parse(f.name, f.output(f.patches)) // every accepted change parsed
		}
	}
	// A refused deletion keeps its uses, which may in turn refuse another.
	for again := true; again; {
		again = false
		for _, address := range slices.Sorted(maps.Keys(doomed)) {
			if no := e.dangling(address, doomed, current); no != nil {
				refused[address] = no
				delete(doomed, address)
				again = true
				break
			}
		}
	}
	for _, address := range slices.Sorted(maps.Keys(doomed)) {
		bug := e.declared(address, "not deleted: ubitofu's edit did not give the expected value. This is a bug; nothing was written for "+address+".")
		gone := func(out map[*file]*hclsyntax.Body) bool {
			for _, body := range out {
				if resourceBody(body, address) != nil {
					return false
				}
			}
			return true
		}
		own := blocksWhere(goes(func(a string) bool { return a == address }))
		rest := func(source []byte) []string { return untouched(source, own) }
		if no := e.commit(doomed[address], rest, gone, bug); no != nil {
			refused[address] = no
		}
	}
	if len(refused) == 0 {
		return nil
	}
	return refused
}

// Append adds blocks to the end of the named .tf file, creating it if needed.
func (e *Editor) Append(name string, blocks []byte) *Refusal {
	no := func(why string) *Refusal { return &Refusal{File: name, Line: 1, Why: "not changed: " + why} }
	if strings.HasSuffix(name, ".json") {
		return no(whyJSON)
	}
	stem, isTF := strings.CutSuffix(name, ".tf")
	if filepath.Base(name) != name || strings.HasPrefix(name, ".") || (!isTF && !strings.HasSuffix(name, ".tofu")) {
		return no("it is not a configuration file of this module.")
	}
	if isTF && e.files[stem+".tofu"] != nil {
		return no("OpenTofu reads " + stem + ".tofu instead of this file.")
	}
	added, diags := hclsyntax.ParseConfig(blocks, name, hcl.InitialPos)
	if diags.HasErrors() {
		return no("the new block does not parse.")
	}
	body, _ := added.Body.(*hclsyntax.Body)
	for _, b := range body.Blocks {
		if b.Type != "resource" || len(b.Labels) != 2 {
			continue
		}
		address := b.Labels[0] + "." + b.Labels[1]
		taken := e.m.Resources[address] != nil
		for _, f := range e.files {
			if parsed, ok := parse(f.name, f.appended); ok && resourceBody(parsed, address) != nil {
				taken = true
			}
		}
		if taken {
			return no(address + " is already declared.")
		}
	}
	f := e.files[name]
	if f == nil {
		f = newFile(name, nil, nil)
	}
	old, before := f.appended, untouched(f.output(f.patches), nothing)
	text := strings.ReplaceAll(strings.ReplaceAll(strings.TrimRight(string(blocks), "\r\n"), "\r\n", "\n"), "\n", f.eol)
	f.appended = slices.Concat(old, []byte(f.eol+text+f.eol))
	after := f.output(f.patches)
	if _, ok := parse(name, after); !ok {
		f.appended = old
		return no("the new block does not parse.")
	}
	// Appending may only add code after what was there.
	if now := untouched(after, nothing); len(now) < len(before) || !slices.Equal(now[:len(before)], before) {
		f.appended = old
		return no("ubitofu's edit did not give the expected value. This is a bug; nothing was written for " + name + ".")
	}
	e.files[name] = f
	return nil
}

const (
	whyComputed = "the value is computed by an expression"
	whyLayout   = "ubitofu cannot rewrite this layout safely"
	whyJSON     = "ubitofu does not edit JSON configuration."
)

// resource finds the block a change applies to, or says why it has none.
func (e *Editor) resource(address string, c Change) (*module.Resource, *file, *Refusal) {
	r, no := e.editable(address, "not changed: ")
	if no != nil {
		return nil, nil, no
	}
	if len(c.Path) == 0 || c.Path[0].Name == "" {
		return nil, nil, e.declared(address, "not changed: no setting was named for "+address+".")
	}
	for _, o := range r.Overrides {
		if o.Body == nil || sets(o.Body, address, c.Path[0].Name) {
			return nil, nil, e.declared(address, "not changed: "+address+" is also set in an override file ("+o.Name+").")
		}
	}
	return r, e.files[r.File.Name], nil
}

func (e *Editor) editable(address, verb string) (*module.Resource, *Refusal) {
	if rest, ok := strings.CutPrefix(address, "module."); ok {
		no := &Refusal{Why: verb + address + " is in a module."}
		name, _, _ := strings.Cut(rest, ".")
		name, _, _ = strings.Cut(name, "[")
		for _, f := range e.m.Files {
			if f.Body == nil {
				continue
			}
			for _, b := range f.Body.Blocks {
				if b.Type == "module" && len(b.Labels) == 1 && b.Labels[0] == name {
					no.File, no.Line = f.Name, b.DefRange().Start.Line
				}
			}
		}
		return nil, no
	}
	base, _, keyed := strings.Cut(address, "[")
	r := e.m.Resources[base]
	switch {
	case r == nil:
		return nil, &Refusal{Why: verb + address + " is not declared."}
	case r.Block == nil:
		return nil, e.declared(base, verb+whyJSON)
	}
	for _, name := range []string{"for_each", "count"} {
		if a := r.Block.Body.Attributes[name]; a != nil {
			return nil, &Refusal{r.File.Name, a.SrcRange.Start.Line, verb + base + " uses " + name + ". Edit the collection it reads."}
		}
	}
	if keyed {
		return nil, e.declared(base, verb+address+" is not declared.")
	}
	return r, nil
}

func (e *Editor) declared(address, why string) *Refusal {
	r := e.m.Resources[address]
	return &Refusal{r.File.Name, r.Range.Start.Line, why}
}

// deletion is the patches that remove one resource and its import blocks.
func (e *Editor) deletion(address string) (map[*file][]patch, *Refusal) {
	r, no := e.editable(address, "not deleted: ")
	if no != nil {
		return nil, no
	}
	if len(r.Overrides) > 0 {
		return nil, e.declared(address, "not deleted: "+address+" is also set in an override file ("+r.Overrides[0].Name+").")
	}
	f := e.files[r.File.Name]
	patches := map[*file][]patch{f: {f.cutBlock(r.Block, true)}}
	for _, i := range e.m.Imports {
		if i.To != address && !strings.HasPrefix(i.To, address+"[") {
			continue
		}
		if i.Block == nil {
			return nil, &Refusal{i.File.Name, i.Range.Start.Line, "not deleted: " + whyJSON}
		}
		f := e.files[i.File.Name]
		patches[f] = append(patches[f], f.cutBlock(i.Block, true))
	}
	for f, p := range patches {
		if _, ok := merge(f.patches, p); !ok {
			return nil, e.declared(address, "not deleted: it overlaps another change of this run.")
		}
	}
	return patches, nil
}

// dangling refuses a deletion that would leave a use of the resource behind.
func (e *Editor) dangling(address string, doomed map[string]map[*file][]patch, current map[*file]*hclsyntax.Body) *Refusal {
	leaving := goes(func(a string) bool { return doomed[a] != nil })
	var uses []Refusal
	for f, body := range current {
		for _, line := range usesOf(body, address, leaving) {
			uses = append(uses, Refusal{File: f.name, Line: line})
		}
	}
	for _, ref := range e.m.References(address) {
		if strings.HasSuffix(ref.File, ".json") && doomed[ref.From] == nil {
			uses = append(uses, Refusal{File: ref.File, Line: ref.Line})
		}
	}
	if len(uses) == 0 {
		return nil
	}
	slices.SortFunc(uses, func(a, b Refusal) int {
		if c := strings.Compare(a.File, b.File); c != 0 {
			return c
		}
		return a.Line - b.Line
	})
	var at []string
	for _, u := range slices.Compact(uses) {
		at = append(at, fmt.Sprintf("%s:%d", u.File, u.Line))
	}
	return e.declared(address, "not deleted: "+address+" was deleted in UniFi but is still used at "+
		strings.Join(at, ", ")+". Remove those uses first.")
}

// goes reports the blocks that a deletion takes: resources and their imports.
func goes(deleted func(address string) bool) func(*hclsyntax.Block) bool {
	return func(b *hclsyntax.Block) bool {
		switch {
		case b.Type == "resource" && len(b.Labels) == 2:
			return deleted(b.Labels[0] + "." + b.Labels[1])
		case b.Type == "import" && b.Body.Attributes["to"] != nil:
			return slices.ContainsFunc(b.Body.Attributes["to"].Expr.Variables(), func(t hcl.Traversal) bool {
				return deleted(module.ResourceOf(t))
			})
		}
		return false
	}
}

// span picks the parts of a file that one change may rewrite.
type span func(*hclsyntax.Body) []hcl.Range

func nothing(*hclsyntax.Body) []hcl.Range { return nil }

func blocksWhere(match func(*hclsyntax.Block) bool) span {
	return func(body *hclsyntax.Body) []hcl.Range {
		var out []hcl.Range
		for _, b := range body.Blocks {
			if match(b) {
				out = append(out, b.Range())
			}
		}
		return out
	}
}

// view is what a change must leave as it was in one file.
type view func(source []byte) []string

// around is the code outside the target of a change to one resource.
func (e *Editor) around(address string, path Path) view {
	return func(source []byte) []string {
		out := untouched(source, setting(address, path[0].Name))
		body, ok := parse("", source)
		if !ok {
			return nil
		}
		tokens, _ := hclsyntax.LexConfig(source, "", hcl.InitialPos) // it parsed
		w := &siblings{e: e, tokens: tokens, out: out}
		if r := resourceBody(body, address); r != nil {
			w.body(r, path)
		}
		return w.out
	}
}

// setting is the argument or blocks called name in one resource.
func setting(address, name string) span {
	return func(body *hclsyntax.Body) []hcl.Range {
		r := resourceBody(body, address)
		if r == nil {
			return nil
		}
		out := blocksWhere(func(b *hclsyntax.Block) bool { return b.Type == name })(r)
		if a := r.Attributes[name]; a != nil {
			out = append(out, a.SrcRange)
		}
		return out
	}
}

// untouched is the code of source outside own. Newlines and comments are left
// out, since cuts and formatting move them.
func untouched(source []byte, own span) []string {
	body, ok := parse("", source)
	if !ok {
		return nil
	}
	skip := own(body)
	tokens, _ := hclsyntax.LexConfig(source, "", hcl.InitialPos) // it parsed
	var out []string
	for _, t := range tokens {
		at := t.Range.Start.Byte
		if t.Type == hclsyntax.TokenNewline || t.Type == hclsyntax.TokenComment || t.Type == hclsyntax.TokenEOF ||
			slices.ContainsFunc(skip, func(r hcl.Range) bool { return r.Start.Byte <= at && at < r.End.Byte }) {
			continue
		}
		out = append(out, string(t.Bytes))
	}
	return out
}

// commit accepts the patches if the files still parse, rest reads the same and
// verify agrees.
func (e *Editor) commit(patches map[*file][]patch, rest view, verify func(map[*file]*hclsyntax.Body) bool, bug *Refusal) *Refusal {
	merged := map[*file][]patch{}
	out := map[*file]*hclsyntax.Body{}
	for f, p := range patches {
		all, ok := merge(f.patches, p)
		if !ok {
			return &Refusal{bug.File, bug.Line, "not changed: it overlaps another change of this run."}
		}
		after := f.output(all)
		if out[f], ok = parse(f.name, after); !ok || !slices.Equal(rest(f.output(f.patches)), rest(after)) {
			return bug
		}
		merged[f] = all
	}
	if !verify(out) {
		return bug
	}
	for f, all := range merged {
		f.patches = all
	}
	return nil
}

// eval reads an expression. It fails on anything it cannot see all of.
func (e *Editor) eval(x hclsyntax.Expression) (cty.Value, bool) {
	v, diags := x.Value(e.ctx)
	if diags.HasErrors() || v.ContainsMarked() || !v.IsWhollyKnown() {
		return cty.NilVal, false
	}
	return v, true
}

// blockMatches reports whether every argument written in b agrees with want.
func (e *Editor) blockMatches(b *hclsyntax.Block, want value.Value, unordered bool) bool {
	if want.Kind() != value.KindObject {
		return false
	}
	members := want.Members()
	for name, a := range b.Body.Attributes {
		have, ok := e.eval(a.Expr)
		if !ok || !matches(have, member(members, name), unordered) {
			return false
		}
	}
	return true
}

func member(members map[string]value.Value, name string) value.Value {
	if v, ok := members[name]; ok {
		return v
	}
	return value.Null()
}

// matches reports whether have is want. A missing object member equals a null one.
func matches(have cty.Value, want value.Value, unordered bool) bool {
	switch want.Kind() {
	case value.KindSecret:
		return value.Equal(value.Secret(value.FromCty(have)), want)
	case value.KindObject:
		if have.IsNull() || !have.Type().IsObjectType() && !have.Type().IsMapType() {
			return false
		}
		members, got := want.Members(), have.AsValueMap()
		for name, v := range got {
			if !matches(v, member(members, name), unordered) {
				return false
			}
		}
		for name, v := range members {
			if _, ok := got[name]; !ok && v.Kind() != value.KindNull {
				return false
			}
		}
		return true
	case value.KindList:
		if have.IsNull() || !have.CanIterateElements() || have.Type().IsObjectType() || have.Type().IsMapType() {
			return false
		}
		got, elements := have.AsValueSlice(), want.Elements()
		if len(got) != len(elements) {
			return false
		}
		for i, v := range got {
			if !unordered {
				if !matches(v, elements[i], unordered) {
					return false
				}
				continue
			}
			j := slices.IndexFunc(elements, func(w value.Value) bool { return matches(v, w, unordered) })
			if j < 0 {
				return false
			}
			elements = slices.Delete(elements, j, j+1)
		}
		return true
	}
	return value.Equal(value.FromCty(have), want)
}

func parse(name string, source []byte) (*hclsyntax.Body, bool) {
	f, diags := hclsyntax.ParseConfig(bytes.Clone(source), name, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, false
	}
	body, ok := f.Body.(*hclsyntax.Body)
	return body, ok
}

func resourceBody(body *hclsyntax.Body, address string) *hclsyntax.Body {
	for _, b := range body.Blocks {
		if b.Type == "resource" && len(b.Labels) == 2 && b.Labels[0]+"."+b.Labels[1] == address {
			return b.Body
		}
	}
	return nil
}

// sets reports whether an override file's block for address gives name.
func sets(body *hclsyntax.Body, address, name string) bool {
	r := resourceBody(body, address)
	if r == nil {
		return false
	}
	return r.Attributes[name] != nil || slices.ContainsFunc(r.Blocks, func(b *hclsyntax.Block) bool {
		return b.Type == name || b.Type == "dynamic" && slices.Contains(b.Labels, name)
	})
}

// usesOf is the lines that read the resource, outside blocks that go. Moved and
// removed blocks do not count.
func usesOf(body *hclsyntax.Body, address string, goes func(*hclsyntax.Block) bool) []int {
	var lines []int
	var walk func(*hclsyntax.Body)
	walk = func(body *hclsyntax.Body) {
		for _, a := range body.Attributes {
			for _, t := range a.Expr.Variables() {
				if module.ResourceOf(t) == address {
					lines = append(lines, t.SourceRange().Start.Line)
				}
			}
		}
		for _, b := range body.Blocks {
			walk(b.Body)
		}
	}
	for _, b := range body.Blocks {
		if b.Type != "moved" && b.Type != "removed" && !goes(b) {
			walk(b.Body)
		}
	}
	return lines
}
