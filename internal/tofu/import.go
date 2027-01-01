// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package tofu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	tfjson "github.com/hashicorp/terraform-json"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/value"
)

const (
	// importFile holds import blocks while the provider reads new objects.
	importFile   = "ubitofu-imports.tf"
	importMarker = "# ubitofu: temporary, removed when the run ends\n"
)

// Import asks for one object. Address must not be declared by the module.
type Import struct{ Address, ID string }

// Read is what the provider read for one import, or why it refused.
type Read struct {
	Values  value.Value
	Refused string
}

// ReadImports has the provider read objects that no code declares, writing no
// state. The result is by address. Call it after a plan that succeeded.
func (r *Runner) ReadImports(ctx context.Context, schema Schema, imports []Import) (map[string]Read, error) {
	out := map[string]Read{}
	refused := 0
	pending := [][]Import{imports}
	for len(pending) > 0 {
		group := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if len(group) == 0 {
			continue
		}
		plan, err := r.planImports(ctx, schema, group)
		var others []diagnostic
		if err != nil {
			// A refused import fails the whole plan without saying which, so
			// halve the group until each refusal stands alone.
			var exit *exec.ExitError
			if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 {
				return nil, err
			}
			var failed *planFailed
			if errors.As(err, &failed) {
				others = unexcused(schema, group, plan, failed.diags)
			}
			// Secrets tofu left out of its own config are no refusal: the code
			// will read them from variables, and the object was read in full.
			if failed == nil || len(others) > 0 || !readAll(plan, group) {
				if half := len(group) / 2; half > 0 {
					pending = append(pending, group[half:], group[:half])
					continue
				}
				why := err.Error()
				if len(others) > 0 {
					why = fmt.Sprintf("tofu plan: %v%s", exit, r.diagnostics(summaries(others)))
				}
				out[group[0].Address] = Read{Refused: why}
				refused++
				continue
			}
		}
		live := map[string]value.Value{}
		for _, c := range plan.Changes {
			// A failed plan does not mark what it was importing.
			if c.Importing || err != nil {
				live[c.Address] = c.Live
			}
		}
		for _, i := range group {
			if v, ok := live[i.Address]; ok {
				out[i.Address] = Read{Values: v}
			} else {
				out[i.Address] = Read{Refused: "the plan did not read it"}
			}
		}
	}
	// Nothing imported: if the plain plan now fails too, the imports were not
	// what was wrong.
	if refused > 0 && refused == len(imports) {
		if _, err := r.Plan(ctx, schema); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// readAll reports whether the plan holds what the provider read for each import.
func readAll(plan Plan, group []Import) bool {
	return !slices.ContainsFunc(group, func(i Import) bool {
		return !slices.ContainsFunc(plan.Changes, func(c Change) bool {
			return c.Address == i.Address && c.Live.Kind() == value.KindObject
		})
	})
}

var (
	missingAttribute = regexp.MustCompile(`for the (\S+) attribute as`)
	oneOfAttributes  = regexp.MustCompile(`^At least one attribute out of \[(.+)\] must be specified$`)
	elementIndex     = regexp.MustCompile(`\[(?:[^\[\]]|\[[^\[\]]*\])*\]`)
)

// unexcused returns the errors that are more than a secret missing from the
// config tofu generated for an import.
func unexcused(schema Schema, group []Import, plan Plan, diags []diagnostic) []diagnostic {
	return slices.DeleteFunc(slices.Clone(diags), func(d diagnostic) bool {
		if !slices.ContainsFunc(group, func(i Import) bool { return i.Address == d.Address }) {
			return false
		}
		typ, _, _ := strings.Cut(d.Address, ".")
		switch d.Summary {
		case "Missing Configuration for Required Attribute":
			path := missingAttribute.FindStringSubmatch(d.Detail)
			if path == nil {
				return false
			}
			a := Attribute(schema[typ], attributePath(path[1]))
			return a != nil && a.Required && a.Sensitive
		case "Invalid Attribute Combination":
			return oneOfSecrets(schema[typ], plan, d)
		}
		return false
	})
}

// oneOfSecrets reports a "one of these" rule over secrets alone, one of which
// the live object holds, so that the code can ask for it.
func oneOfSecrets(block *tfjson.SchemaBlock, plan Plan, d diagnostic) bool {
	list := oneOfAttributes.FindStringSubmatch(d.Detail)
	if list == nil {
		return false
	}
	held := false
	for _, expression := range strings.Split(elementIndex.ReplaceAllString(list[1], ""), ",") {
		path := attributePath(expression)
		a := Attribute(block, path)
		if a == nil || !a.Sensitive && !a.WriteOnly {
			return false
		}
		held = held || slices.ContainsFunc(plan.Changes, func(c Change) bool {
			v := c.Live
			for _, name := range path {
				v = v.Members()[name]
			}
			return c.Address == d.Address && v.Kind() == value.KindSecret
		})
	}
	return held
}

// attributePath splits a path as a diagnostic spells it, where "<" steps back
// to the parent, and drops element indexes.
func attributePath(expression string) []string {
	var path []string
	for _, name := range strings.Split(elementIndex.ReplaceAllString(expression, ""), ".") {
		if name == "<" && len(path) > 0 {
			path = path[:len(path)-1]
			continue
		}
		path = append(path, name)
	}
	return path
}

// Attribute is the schema of the attribute at path, nil if there is none.
func Attribute(block *tfjson.SchemaBlock, path []string) *tfjson.SchemaAttribute {
	if block == nil {
		return nil
	}
	attributes, blocks := block.Attributes, block.NestedBlocks
	for i, name := range path {
		a := attributes[name]
		switch {
		case a != nil && i == len(path)-1:
			return a
		case a != nil && a.AttributeNestedType != nil:
			attributes, blocks = a.AttributeNestedType.Attributes, nil
		case blocks[name] != nil && blocks[name].Block != nil:
			attributes, blocks = blocks[name].Block.Attributes, blocks[name].Block.NestedBlocks
		default:
			return nil
		}
	}
	return nil
}

func (r *Runner) planImports(ctx context.Context, schema Schema, imports []Import) (Plan, error) {
	f := hclwrite.NewEmptyFile()
	for _, i := range imports {
		to, diags := hclsyntax.ParseTraversalAbs([]byte(i.Address), "", hcl.InitialPos)
		if diags.HasErrors() {
			return Plan{}, fmt.Errorf("import address %q is not an address", i.Address)
		}
		body := f.Body().AppendNewBlock("import", nil).Body()
		body.SetAttributeTraversal("to", to)
		body.SetAttributeValue("id", cty.StringVal(i.ID))
	}
	data := append([]byte(importMarker), f.Bytes()...)
	path := filepath.Join(r.dir, importFile)
	if err := writeImportFile(r.dir, path, data, os.Link); err != nil {
		return Plan{}, err
	}
	defer func() { _ = os.Remove(path) }()
	// tofu insists on somewhere to write config for them; it is not wanted.
	return r.plan(ctx, schema, func(dir string) []string {
		return []string{"-json", "-generate-config-out=" + filepath.Join(dir, "generated.tf")}
	})
}

// writeImportFile creates path exclusively, falling back from hardlink when the
// filesystem refuses links (e.g. VirtioFS, 9p, FUSE, exFAT).
func writeImportFile(dir, path string, data []byte, link func(string, string) error) error {
	temp, err := os.CreateTemp(dir, ".ubitofu-tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	_, err = temp.Write(data)
	if err := errors.Join(err, temp.Close()); err != nil {
		return err
	}
	err = link(temp.Name(), path)
	if err == nil || errors.Is(err, fs.ErrExist) {
		return err
	}
	if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.ENOTSUP) &&
		!errors.Is(err, syscall.ENOSYS) && !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if err := errors.Join(werr, f.Close()); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// removeImportFile removes what a killed run left, and nothing else.
func removeImportFile(dir string) error {
	path := filepath.Join(dir, importFile)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var data []byte
	if info.Mode().IsRegular() {
		if data, err = os.ReadFile(path); err != nil {
			return err
		}
	}
	if !bytes.HasPrefix(data, []byte(importMarker)) {
		return fmt.Errorf("%s: ubitofu needs this name for a temporary file and did not write this one; rename it", path)
	}
	return os.Remove(path)
}
