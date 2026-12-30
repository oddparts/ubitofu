// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/edit"
	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/module"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

// outdated reports how saved is not what the code and UniFi ask for now. Each
// write must be one the fresh plan makes too. An apply writes a changed object's
// other settings as well, so all that UniFi holds counts, but not what only the
// provider sets.
func outdated(m *module.Module, schema tofu.Schema, saved, now tofu.Plan) []merge.Decision {
	var out []merge.Decision
	for _, c := range saved.Changes {
		if !c.Applies {
			continue
		}
		fresh := change(now, c.Address)
		seen := map[string]bool{}
		say := func(at string) {
			if !seen[at] {
				out = append(out, merge.Decision{
					Kind: merge.Attention, Reason: merge.PlanStale, Address: c.Address, Type: c.Type, Path: at,
				})
			}
			seen[at] = true
		}
		same := slices.Equal(c.Actions, fresh.Actions) && c.ImportID == fresh.ImportID &&
			text(c.Live, "id") == text(fresh.Live, "id")
		if !same {
			say("")
		}
		var paths []cty.Path
		if strings.HasPrefix(c.Type, "unifi_") {
			paths = value.Diff(c.Live, fresh.Live)
		}
		if same {
			planned(nil, c.Desired, fresh.Desired, m.ReadsClock(), func(at cty.Path) { paths = append(paths, at.Copy()) })
		}
		for _, path := range paths {
			at, steps := "", []edit.Step(nil)
			for _, step := range path {
				if step, ok := step.(cty.GetAttrStep); ok {
					at, steps = merge.Member(at, step.Name), append(steps, edit.Step{Name: step.Name})
				}
			}
			if computed, _ := schemaAt(schema[c.Type], steps); !computed {
				say(at)
			}
		}
	}
	return out
}

// change is what a plan says of an address, or that it does not exist.
func change(p tofu.Plan, address string) tofu.Change {
	for _, c := range p.Changes {
		if c.Address == address {
			return c
		}
	}
	return tofu.Change{Address: address, Base: value.Null(), Desired: value.Null(), Live: value.Null()}
}

// planned visits where two planned values differ. Unlike value.Diff it takes a
// value that is known in only one of them for a difference, and with clock also
// one that neither knows, which can be the time.
func planned(at cty.Path, a, b value.Value, clock bool, visit func(at cty.Path)) {
	switch {
	case !clock && a.Kind() == value.KindUnknown && b.Kind() == value.KindUnknown || value.Equal(a, b):
	case a.Kind() == value.KindObject && b.Kind() == value.KindObject:
		x, y := a.Members(), b.Members()
		names := slices.AppendSeq(slices.Collect(maps.Keys(x)), maps.Keys(y))
		slices.Sort(names)
		for _, name := range slices.Compact(names) {
			planned(append(at, cty.GetAttrStep{Name: name}), x[name], y[name], clock, visit)
		}
	case a.Kind() == value.KindList && b.Kind() == value.KindList && len(a.Elements()) == len(b.Elements()):
		other := b.Elements()
		for i, element := range a.Elements() {
			planned(append(at, cty.IndexStep{Key: cty.NumberIntVal(int64(i))}), element, other[i], clock, visit)
		}
	default:
		visit(at)
	}
}

// sameCode refuses a plan file made from other configuration files than the ones
// in dir. A plan file is a zip archive that holds a copy of them.
func sameCode(file, dir string) error {
	archive, err := zip.OpenReader(file)
	if err != nil {
		return fmt.Errorf("the saved plan does not say which code it was made from: %w", err)
	}
	defer func() { _ = archive.Close() }()
	planned := map[string][]byte{}
	for _, f := range archive.File {
		name, ok := strings.CutPrefix(f.Name, "tfconfig/")
		if !ok {
			continue
		}
		r, err := f.Open()
		if err != nil {
			return fmt.Errorf("read the saved plan: %w", err)
		}
		planned[name], err = io.ReadAll(r)
		if err = errors.Join(err, r.Close()); err != nil {
			return fmt.Errorf("read the saved plan: %w", err)
		}
	}
	var modules []struct{ Key, Dir string }
	if json.Unmarshal(planned["modules.json"], &modules) != nil || len(modules) == 0 {
		return errors.New("the saved plan does not say which code it was made from")
	}
	delete(planned, "modules.json")
	now := map[string][]byte{}
	for _, module := range modules {
		files, err := moduleFiles(dir, module.Dir)
		if err != nil {
			return err
		}
		for name, source := range files {
			now["m-"+module.Key+"/"+name] = source
		}
	}
	if !maps.EqualFunc(planned, now, bytes.Equal) {
		return errors.New("the saved plan was made from other code than this; make a new plan")
	}
	return nil
}

func moduleFiles(root, dir string) (map[string][]byte, error) {
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	m, err := module.Load(dir)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for _, f := range m.Files {
		out[f.Name] = f.Source
	}
	return out, nil
}
