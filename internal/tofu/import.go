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

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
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
		if err != nil {
			// A refused import fails the whole plan without saying which, so
			// halve the group until each refusal stands alone.
			var exit *exec.ExitError
			if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 {
				return nil, err
			}
			if half := len(group) / 2; half > 0 {
				pending = append(pending, group[half:], group[:half])
			} else {
				out[group[0].Address] = Read{Refused: err.Error()}
				refused++
			}
			continue
		}
		live := map[string]value.Value{}
		for _, c := range plan.Changes {
			if c.Importing {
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
	// Linked into place, so the file is never seen without its marker and never
	// replaces one that is there.
	temp, err := os.CreateTemp(r.dir, ".ubitofu-tmp-*")
	if err != nil {
		return Plan{}, err
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	_, err = temp.Write(append([]byte(importMarker), f.Bytes()...))
	if err := errors.Join(err, temp.Close()); err != nil {
		return Plan{}, err
	}
	path := filepath.Join(r.dir, importFile)
	if err := os.Link(temp.Name(), path); err != nil {
		return Plan{}, err
	}
	defer func() { _ = os.Remove(path) }()
	// tofu insists on somewhere to write config for them; it is not wanted.
	return r.plan(ctx, schema, func(dir string) []string {
		return []string{"-generate-config-out=" + filepath.Join(dir, "generated.tf")}
	})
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
