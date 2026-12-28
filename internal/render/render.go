// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package render writes the resource and import blocks of objects to be taken
// into code, from what the provider read for each. It changes no file.
package render

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/hashicorp/hcl/v2/json"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/module"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

// Object is one unmanaged object to add to the module.
type Object struct {
	Type, ImportID string
	Name           string      // hint for the resource label
	Read           value.Value // what the provider read
}

// Known is an object already in code. References are made only to those the
// module declares, so leave out any that this run deletes.
type Known struct {
	Address string // as in a plan, or data.type.name
	ID      string // the provider's id attribute
}

// Input is everything one rendering looks at.
type Input struct {
	Module  *module.Module
	Schema  tofu.Schema
	Objects []Object
	Known   []Known
	// Secrets are attributes to treat as secret although the schema does not
	// say so, by type and dotted path without indexes.
	Secrets map[string]map[string]bool
}

// File is text for edit.Editor.Append.
type File struct {
	Name   string
	Blocks []byte
}

// Added is one rendered object.
type Added struct {
	Address, Type, ImportID string
	// Written is the settings the code gives as literals or references, as
	// merge.Adopted takes them. A value read from a variable is Unknown.
	Written value.Value
}

// Variable is a secret the code reads from a sensitive variable, whose TF_VAR_
// value a person has to set.
type Variable struct {
	Name    string
	Address string
	Path    string
}

// Withheld is a secret setting of an added object that the provider returned no
// value for and the code leaves out. Unset looks the same.
type Withheld struct {
	Address, Type string
	Path          string
}

// Refused is an object that was not rendered. Why never quotes a value.
type Refused struct {
	Type, ImportID string
	Why            string
}

// Result is in a fixed order, whatever the order of the input.
type Result struct {
	Files     []File // the variables file first
	Added     []Added
	Variables []Variable
	Withheld  []Withheld
	Refused   []Refused
}

const (
	resourceFile = "reconciled_new"
	variableFile = "unifi-variables"
)

type resource struct {
	Object
	label, address string
	block          *hclwrite.Block
	written        value.Value
}

// Render writes the blocks of every object it can. One it cannot write does not
// stop the others.
func Render(in Input) Result {
	var out Result
	objects := slices.Clone(in.Objects)
	slices.SortFunc(objects, func(a, b Object) int {
		return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(slug(a.Name), slug(b.Name)),
			cmp.Compare(a.Name, b.Name), cmp.Compare(a.ImportID, b.ImportID))
	})
	refuse := func(o Object, why string) {
		out.Refused = append(out.Refused, Refused{o.Type, o.ImportID, why})
	}

	taken := takenAddresses(in)
	seen := map[[2]string]bool{}
	var resources []*resource
	// The first pass finds what can be written and what would refer to what.
	links := newLinker(in)
	for _, o := range objects {
		switch {
		case seen[[2]string{o.Type, o.ImportID}]:
			refuse(o, "it was given twice")
			continue
		case in.Schema[o.Type] == nil:
			refuse(o, "the provider has no such resource type")
			continue
		case o.Read.Kind() != value.KindObject:
			refuse(o, "the provider read nothing")
			continue
		}
		seen[[2]string{o.Type, o.ImportID}] = true
		r := &resource{Object: o, label: slug(o.Name)}
		for i := 2; taken[o.Type+"."+r.label]; i++ {
			r.label = fmt.Sprintf("%s_%d", slug(o.Name), i)
		}
		r.address = o.Type + "." + r.label
		taken[r.address] = true
		if _, err := write(in, r, nil, nil); err != nil {
			refuse(o, err.Error())
			continue
		}
		resources = append(resources, r)
	}
	for _, r := range resources {
		links.add(r.address, r.Read.Members()["id"])
	}
	for _, r := range resources {
		_, _ = write(in, r, links, nil) // it rendered in the first pass
	}
	links.breakCycles()

	vars := &variables{declared: declaredVariables(in.Module), used: map[string]bool{}}
	byFile := map[string]*hclwrite.File{}
	for _, r := range resources {
		wrote, _ := write(in, r, links, vars)
		name := fileFor(in.Module, r.Type)
		if byFile[name] == nil {
			byFile[name] = hclwrite.NewEmptyFile()
		}
		body := byFile[name].Body()
		imp := body.AppendNewBlock("import", nil).Body()
		imp.SetAttributeTraversal("to", hcl.Traversal{hcl.TraverseRoot{Name: r.Type}, hcl.TraverseAttr{Name: r.label}})
		imp.SetAttributeValue("id", cty.StringVal(r.ImportID))
		body.AppendNewline()
		body.AppendBlock(r.block)
		body.AppendNewline()
		out.Added = append(out.Added, Added{r.address, r.Type, r.ImportID, r.written})
		out.Variables = append(out.Variables, wrote.declare...)
		out.Withheld = append(out.Withheld, wrote.withheld...)
	}

	slices.SortFunc(out.Variables, func(a, b Variable) int { return cmp.Compare(a.Name, b.Name) })
	slices.SortFunc(out.Withheld, func(a, b Withheld) int {
		return cmp.Or(cmp.Compare(a.Address, b.Address), cmp.Compare(a.Path, b.Path))
	})
	stubs := hclwrite.NewEmptyFile()
	for _, v := range out.Variables {
		if vars.declared[v.Name] {
			continue
		}
		body := stubs.Body().AppendNewBlock("variable", []string{v.Name}).Body()
		body.SetAttributeTraversal("type", hcl.Traversal{hcl.TraverseRoot{Name: "string"}})
		body.SetAttributeValue("sensitive", cty.True)
		stubs.Body().AppendNewline()
	}
	text := func(f *hclwrite.File) []byte {
		return append([]byte(strings.TrimRight(string(hclwrite.Format(f.Bytes())), "\n")), '\n')
	}
	if len(stubs.Body().Blocks()) > 0 {
		out.Files = append(out.Files, File{configName(in.Module, variableFile), text(stubs)})
	}
	names := make([]string, 0, len(byFile))
	for name := range byFile {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		out.Files = append(out.Files, File{name, text(byFile[name])})
	}
	return out
}

// slug turns a controller name into a resource label.
func slug(name string) string {
	var b strings.Builder
	gap := false
	for _, r := range strings.ToLower(name) {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			gap = b.Len() > 0
			continue
		}
		if gap {
			b.WriteByte('_')
			gap = false
		}
		b.WriteRune(r)
	}
	s := b.String()
	switch {
	case s == "":
		return "unnamed"
	case s[0] <= '9':
		return "n_" + s
	}
	return s
}

// bare is an address without any instance key.
func bare(address string) string {
	before, _, _ := strings.Cut(address, "[")
	return before
}

// takenAddresses are those a new label must not reuse: declared, imported,
// still in state, or named by a moved or removed block.
func takenAddresses(in Input) map[string]bool {
	taken := map[string]bool{}
	for address := range in.Module.Resources {
		taken[address] = true
	}
	for _, i := range in.Module.Imports {
		taken[bare(i.To)] = true
	}
	for _, k := range in.Known {
		taken[bare(k.Address)] = true
	}
	for _, f := range in.Module.Files {
		if f.Body == nil {
			continue
		}
		for _, b := range f.Body.Blocks {
			if b.Type != "moved" && b.Type != "removed" {
				continue
			}
			for _, a := range b.Body.Attributes {
				for _, t := range a.Expr.Variables() {
					taken[module.ResourceOf(t)] = true
				}
			}
		}
	}
	return taken
}

func declaredVariables(m *module.Module) map[string]bool {
	out := map[string]bool{}
	for _, f := range m.Files {
		if f.Body != nil {
			for _, b := range f.Body.Blocks {
				if b.Type == "variable" && len(b.Labels) == 1 {
					out[b.Labels[0]] = true
				}
			}
			continue
		}
		parsed, diags := json.Parse(f.Source, f.Name)
		if diags.HasErrors() {
			continue // module.Load already parsed it
		}
		content, _, _ := parsed.Body.PartialContent(&hcl.BodySchema{
			Blocks: []hcl.BlockHeaderSchema{{Type: "variable", LabelNames: []string{"name"}}},
		})
		for _, b := range content.Blocks {
			out[b.Labels[0]] = true
		}
	}
	return out
}

// fileFor is the one file that already holds the type, else a file of our own.
func fileFor(m *module.Module, typ string) string {
	holding := map[string]bool{}
	for _, r := range m.Resources {
		if strings.HasPrefix(r.Address, typ+".") {
			holding[r.File.Name] = true
		}
	}
	for name := range holding {
		if len(holding) == 1 && !strings.HasSuffix(name, ".json") {
			return name
		}
	}
	return configName(m, resourceFile)
}

// configName is stem.tf, or stem.tofu where that replaces it.
func configName(m *module.Module, stem string) string {
	if slices.ContainsFunc(m.Files, func(f *module.File) bool { return f.Name == stem+".tofu" }) {
		return stem + ".tofu"
	}
	return stem + ".tf"
}

// variables names the secrets of one run. Nil only tries the names out.
type variables struct {
	declared, used map[string]bool
}

func (v *variables) name(base string) string {
	if v == nil {
		return base
	}
	name := base
	for i := 2; v.used[name]; i++ {
		name = fmt.Sprintf("%s_%d", base, i)
	}
	v.used[name] = true
	return name
}

// referenceTokens reads address.id.
func referenceTokens(address string) (hclwrite.Tokens, bool) {
	t, diags := hclsyntax.ParseTraversalAbs([]byte(address), "", hcl.InitialPos)
	if diags.HasErrors() {
		return nil, false
	}
	return hclwrite.TokensForTraversal(append(t, hcl.TraverseAttr{Name: "id"})), true
}
