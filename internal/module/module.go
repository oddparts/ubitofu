// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package module indexes an OpenTofu root module: its files, resources, import
// blocks and the uses of each resource.
package module

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/hashicorp/hcl/v2/json"
	"github.com/zclconf/go-cty/cty"
)

// Module is the configuration OpenTofu would load from one directory.
type Module struct {
	// Files are sorted by name, without the .tf files a .tofu file replaces.
	Files     []*File
	Resources map[string]*Resource // by type.name
	Imports   []Import

	refs map[string][]Ref
}

// File is one configuration file as read. Byte ranges index into Source.
type File struct {
	Name   string
	Source []byte
	Body   *hclsyntax.Body // nil for JSON

	json     hcl.Body
	override bool
}

// Resource is one managed resource.
type Resource struct {
	Address   string
	File      *File
	Range     hcl.Range
	Block     *hclsyntax.Block // nil for JSON
	Overrides []*File          // override files that also declare it
}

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

var timestamp = regexp.MustCompile(`\btimestamp\s*\(`)

// ReadsClock reports whether the code calls timestamp(). No plan knows its value,
// so two plans that write another time look alike.
func (m *Module) ReadsClock() bool {
	return slices.ContainsFunc(m.Files, func(f *File) bool { return timestamp.Match(f.Source) })
}

// Import is one import block.
type Import struct {
	To    string // target address without a computed key, or "" if it has another form
	File  *File
	Range hcl.Range
	Block *hclsyntax.Block // nil for JSON
}

// Ref is one use of a resource.
type Ref struct {
	File string
	Line int
	From string // resource whose block or import block holds the use, if any
}

// Load reads and parses the root module in dir. Errors name the file and line
// and never quote a value, which may be a secret.
func Load(dir string) (*Module, error) {
	files, err := read(dir)
	if err != nil {
		return nil, err
	}
	m := &Module{Files: files, Resources: map[string]*Resource{}, refs: map[string][]Ref{}}
	// Override files go last, so that every resource they change is known.
	for _, override := range []bool{false, true} {
		for _, f := range files {
			if f.override != override {
				continue
			}
			if f.Body != nil {
				err = m.native(f)
			} else {
				err = m.jsonFile(f)
			}
			if err != nil {
				return nil, err
			}
		}
	}
	return m, nil
}

// References lists the uses of the resource at address (type.name) outside its
// own declarations, ordered by file and line. Moved and removed blocks do not count.
func (m *Module) References(address string) []Ref {
	refs := slices.Clone(m.refs[address])
	slices.SortFunc(refs, func(a, b Ref) int {
		return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line), cmp.Compare(a.From, b.From))
	})
	return slices.Compact(refs)
}

// ProviderAttributes returns the attribute names set on unaliased provider blocks for name.
func (m *Module) ProviderAttributes(name string) map[string]bool {
	attrs := map[string]bool{}
	for _, f := range m.Files {
		if f.Body != nil {
			for _, b := range f.Body.Blocks {
				if b.Type == "provider" && slices.Equal(b.Labels, []string{name}) && b.Body.Attributes["alias"] == nil {
					for attr := range b.Body.Attributes {
						attrs[attr] = true
					}
				}
			}
			continue
		}
		content, _, _ := f.json.PartialContent(&hcl.BodySchema{
			Blocks: []hcl.BlockHeaderSchema{{Type: "provider", LabelNames: []string{"name"}}},
		})
		for _, b := range content.Blocks {
			if !slices.Equal(b.Labels, []string{name}) {
				continue
			}
			blockAttrs, _ := b.Body.JustAttributes()
			if blockAttrs["alias"] != nil {
				continue
			}
			for attr := range blockAttrs {
				attrs[attr] = true
			}
		}
	}
	return attrs
}

func read(dir string) ([]*File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name()] = !e.IsDir()
	}
	var files []*File
	for _, e := range entries {
		name := e.Name()
		var stem, tofu string
		isJSON := false
		if s, ok := strings.CutSuffix(name, ".tf.json"); ok {
			stem, tofu, isJSON = s, s+".tofu.json", true
		} else if s, ok := strings.CutSuffix(name, ".tofu.json"); ok {
			stem, isJSON = s, true
		} else if s, ok := strings.CutSuffix(name, ".tf"); ok {
			stem, tofu = s, s+".tofu"
		} else if s, ok := strings.CutSuffix(name, ".tofu"); ok {
			stem = s
		} else {
			continue
		}
		// OpenTofu skips hidden files.
		if strings.HasPrefix(name, ".") || names[tofu] {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if info.IsDir() {
			continue
		}
		// Reading a pipe or device could block or never end.
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s: not a regular file", name)
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		f := &File{Name: name, Source: source, override: stem == "override" || strings.HasSuffix(stem, "_override")}
		var parsed *hcl.File
		var diags hcl.Diagnostics
		if isJSON {
			parsed, diags = json.Parse(source, name)
		} else {
			parsed, diags = hclsyntax.ParseConfig(source, name, hcl.InitialPos)
		}
		if diags.HasErrors() {
			return nil, parseError(name, diags)
		}
		if isJSON {
			f.json = parsed.Body
		} else {
			body, ok := parsed.Body.(*hclsyntax.Body)
			if !ok {
				return nil, errors.New(name + ": not native HCL")
			}
			f.Body = body
		}
		files = append(files, f)
	}
	return files, nil
}

// parseError keeps only the summary: a diagnostic's detail can quote the source.
func parseError(name string, diags hcl.Diagnostics) error {
	for _, d := range diags {
		if d.Severity == hcl.DiagError && d.Subject != nil {
			return fmt.Errorf("%s:%d: %s", name, d.Subject.Start.Line, d.Summary)
		}
	}
	return errors.New(name + ": cannot parse")
}

func (m *Module) declare(f *File, typ, name string, at hcl.Range, block *hclsyntax.Block) (string, error) {
	address := typ + "." + name
	r := m.Resources[address]
	switch {
	case f.override && r == nil:
		return "", fmt.Errorf("%s:%d: override of %s, which is not declared", f.Name, at.Start.Line, address)
	case f.override:
		r.Overrides = append(r.Overrides, f)
	case r != nil:
		return "", fmt.Errorf("%s:%d: %s is already declared at %s:%d",
			f.Name, at.Start.Line, address, r.File.Name, r.Range.Start.Line)
	default:
		m.Resources[address] = &Resource{Address: address, File: f, Range: at, Block: block}
	}
	return address, nil
}

func (m *Module) native(f *File) error {
	for _, b := range f.Body.Blocks {
		from := ""
		switch b.Type {
		case "moved", "removed":
			continue
		case "resource":
			if len(b.Labels) == 2 {
				var err error
				from, err = m.declare(f, b.Labels[0], b.Labels[1], b.DefRange(), b)
				if err != nil {
					return err
				}
			}
		case "import":
			if to := b.Body.Attributes["to"]; to != nil {
				t := target(to.Expr)
				m.Imports = append(m.Imports, Import{To: format(t), File: f, Range: b.DefRange(), Block: b})
				from = ResourceOf(t)
			}
		}
		m.body(f, from, b.Body)
	}
	return nil
}

func (m *Module) body(f *File, from string, body *hclsyntax.Body) {
	for _, a := range body.Attributes {
		for _, t := range a.Expr.Variables() {
			m.use(f, from, t, t.SourceRange().Start.Line)
		}
	}
	for _, b := range body.Blocks {
		m.body(f, from, b.Body)
	}
}

func (m *Module) use(f *File, from string, t hcl.Traversal, line int) {
	if to := ResourceOf(t); to != "" && to != from {
		m.refs[to] = append(m.refs[to], Ref{File: f.Name, Line: line, From: from})
	}
}

func (m *Module) jsonFile(f *File) error {
	content, rest, diags := f.json.PartialContent(&hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{
		{Type: "resource", LabelNames: []string{"type", "name"}},
		{Type: "import"},
	}})
	if diags.HasErrors() {
		return parseError(f.Name, diags)
	}
	for _, b := range content.Blocks {
		attrs, diags := b.Body.JustAttributes()
		if diags.HasErrors() {
			return parseError(f.Name, diags)
		}
		from := ""
		if b.Type == "resource" {
			var err error
			from, err = m.declare(f, b.Labels[0], b.Labels[1], b.DefRange, nil)
			if err != nil {
				return err
			}
		} else if to := attrs["to"]; to != nil {
			var t hcl.Traversal
			if parsed := parseString(to.Expr); parsed != nil {
				t = target(parsed)
				from = ResourceOf(t)
				for _, v := range parsed.Variables() {
					m.use(f, from, v, to.Expr.Range().Start.Line)
				}
			}
			m.Imports = append(m.Imports, Import{To: format(t), File: f, Range: b.DefRange})
		}
		for name, a := range attrs {
			m.jsonValue(f, from, name, a.Expr)
		}
	}
	attrs, diags := rest.JustAttributes()
	if diags.HasErrors() {
		return parseError(f.Name, diags)
	}
	for name, a := range attrs {
		if name != "moved" && name != "removed" {
			m.jsonValue(f, "", name, a.Expr)
		}
	}
	return nil
}

func (m *Module) jsonValue(f *File, from, key string, e hcl.Expression) {
	if list, diags := hcl.ExprList(e); !diags.HasErrors() {
		for _, item := range list {
			m.jsonValue(f, from, key, item)
		}
		return
	}
	if pairs, diags := hcl.ExprMap(e); !diags.HasErrors() {
		for _, p := range pairs {
			name := literal(p.Key)
			if name != "//" {
				m.jsonValue(f, from, "", p.Key)
				m.jsonValue(f, from, name, p.Value)
			}
		}
		return
	}
	// These two hold addresses as bare strings, not as ${...} templates.
	if key == "depends_on" || key == "replace_triggered_by" {
		if parsed := parseString(e); parsed != nil {
			for _, t := range parsed.Variables() {
				m.use(f, from, t, e.Range().Start.Line)
			}
		}
	}
	for _, t := range e.Variables() {
		m.use(f, from, t, e.Range().Start.Line)
	}
}

// literal is a JSON string as written, or "" for any other value.
func literal(e hcl.Expression) string {
	v, diags := e.Value(nil)
	if diags.HasErrors() || v.IsNull() || v.Type() != cty.String {
		return ""
	}
	return v.AsString()
}

// parseString reads a JSON string as a native expression, or nil.
func parseString(e hcl.Expression) hclsyntax.Expression {
	parsed, diags := hclsyntax.ParseExpression([]byte(literal(e)), "", hcl.InitialPos)
	if diags.HasErrors() {
		return nil
	}
	return parsed
}

// target is the address an import's "to" names, without a computed instance key.
func target(e hcl.Expression) hcl.Traversal {
	if index, ok := e.(*hclsyntax.IndexExpr); ok {
		return target(index.Collection)
	}
	t, diags := hcl.AbsTraversalForExpr(e)
	if diags.HasErrors() {
		return nil
	}
	return t
}

// ResourceOf is the type.name a traversal reads, or "".
func ResourceOf(t hcl.Traversal) string {
	if len(t) < 2 {
		return ""
	}
	typ, rest := t.RootName(), t[1:]
	// resource.type.name is the long form of type.name.
	if typ == "resource" && len(rest) > 1 {
		if a, ok := rest[0].(hcl.TraverseAttr); ok {
			typ, rest = a.Name, rest[1:]
		}
	}
	switch s := rest[0].(type) {
	case hcl.TraverseAttr:
		return typ + "." + s.Name
	case hcl.TraverseIndex:
		if s.Key.Type() == cty.String && !s.Key.IsNull() {
			return typ + "." + s.Key.AsString()
		}
	}
	return ""
}

// format writes a traversal the way OpenTofu writes addresses.
func format(t hcl.Traversal) string {
	var b strings.Builder
	for _, step := range t {
		switch s := step.(type) {
		case hcl.TraverseRoot:
			b.WriteString(s.Name)
		case hcl.TraverseAttr:
			b.WriteString("." + s.Name)
		case hcl.TraverseIndex:
			b.WriteString("[" + string(hclwrite.TokensForValue(s.Key).Bytes()) + "]")
		}
	}
	return b.String()
}
