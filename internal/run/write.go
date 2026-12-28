// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"oddparts.dev/ubitofu/internal/base"
	"oddparts.dev/ubitofu/internal/module"
)

// Temporary files are hidden, so OpenTofu never reads one.
const tempPrefix = ".ubitofu-tmp-"

// files is what a run writes, by name in the module directory.
type files struct {
	data  map[string][]byte
	names []string // in the order to rename them
}

// check parses every new .tf file and orders the names: variables, other code,
// files that lose a resource, COVERAGE.md and the base file last. An import
// block whose resource is gone would stop the next plan, so it goes first.
func (f *files) check(m *module.Module) error {
	old := map[string]int{}
	for _, file := range m.Files {
		old[file.Name] = resources(file.Body)
	}
	rank := map[string]int{coverageName: 3, base.Name: 4}
	for _, name := range slices.Sorted(maps.Keys(f.data)) {
		if _, ok := rank[name]; ok {
			continue
		}
		parsed, diags := hclsyntax.ParseConfig(f.data[name], name, hcl.InitialPos)
		if diags.HasErrors() {
			return fmt.Errorf("%s: the new file does not parse; this is a bug and nothing was written", name)
		}
		body, _ := parsed.Body.(*hclsyntax.Body)
		switch {
		case strings.Contains(name, "variables"):
			rank[name] = 0
		case resources(body) < old[name]:
			rank[name] = 2
		default:
			rank[name] = 1
		}
	}
	f.names = slices.SortedFunc(maps.Keys(f.data), func(a, b string) int {
		return cmp.Or(cmp.Compare(rank[a], rank[b]), cmp.Compare(a, b))
	})
	return nil
}

func resources(body *hclsyntax.Body) int {
	n := 0
	if body != nil {
		for _, b := range body.Blocks {
			if b.Type == "resource" {
				n++
			}
		}
	}
	return n
}

// unchanged reports the first file that is not what the run read.
func unchanged(dir string, m *module.Module, read map[string][]byte, out files) error {
	changed := func(name string) error {
		return fmt.Errorf("%s changed while ubitofu was running; nothing was written. Run it again", name)
	}
	now, err := module.Load(dir)
	if err != nil {
		return fmt.Errorf("the module changed while ubitofu was running; nothing was written: %w", err)
	}
	sources := map[string][]byte{}
	for _, f := range m.Files {
		sources[f.Name] = f.Source
	}
	for _, f := range now.Files {
		if source, ok := sources[f.Name]; !ok || !bytes.Equal(source, f.Source) {
			return changed(f.Name)
		}
		delete(sources, f.Name)
	}
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		return changed(name)
	}
	for _, name := range slices.Sorted(maps.Keys(read)) {
		data, err := readFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		if (data == nil) != (read[name] == nil) || !bytes.Equal(data, read[name]) {
			return changed(name)
		}
	}
	// A file the run means to create must still be free.
	for _, name := range out.names {
		_, wasRead := read[name]
		if wasRead || slices.ContainsFunc(m.Files, func(f *module.File) bool { return f.Name == name }) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
			return changed(name)
		}
	}
	return nil
}

// write puts every file beside its target, then renames them into place. It
// returns the names written, which on an error may be some of them.
func write(ctx context.Context, opts Options, m *module.Module, read map[string][]byte, out files) ([]string, error) {
	dir := opts.Config.Workdir
	if opts.beforeWrite != nil {
		opts.beforeWrite(out.data)
	}
	if err := unchanged(dir, m, read, out); err != nil {
		return nil, err
	}
	create, rename := opts.writeFile, opts.rename
	if create == nil {
		create = writeTemp
	}
	if rename == nil {
		rename = os.Rename
	}
	var temps, targets []string
	defer func() {
		for _, temp := range temps {
			_ = os.Remove(temp) // gone already if it was renamed
		}
	}()
	for _, name := range out.names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		target, mode := filepath.Join(dir, name), fs.FileMode(0o644)
		// A link is kept: the file it names is replaced.
		if resolved, err := filepath.EvalSymlinks(target); err == nil {
			target = resolved
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if info, err := os.Stat(target); err == nil {
			mode = info.Mode().Perm()
		}
		temp, err := create(target, out.data[name], mode)
		if err != nil {
			return nil, fmt.Errorf("%s: %w; nothing was written", name, err)
		}
		temps, targets = append(temps, temp), append(targets, target)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// From here on the run finishes: stopping would only leave more undone.
	for i, temp := range temps {
		if err := rename(temp, targets[i]); err != nil {
			return out.names[:i], fmt.Errorf("%w\nwritten: %s\nnot written: %s", err,
				cmp.Or(strings.Join(out.names[:i], ", "), "none"), strings.Join(out.names[i:], ", "))
		}
	}
	return out.names, nil
}

// writeTemp writes data to a new file beside target and returns its path.
func writeTemp(target string, data []byte, mode fs.FileMode) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(target), tempPrefix+"*")
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err := errors.Join(err, f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// sweep removes what a killed run left. The caller holds the module's lock.
func sweep(dir string) error {
	left, err := filepath.Glob(filepath.Join(dir, tempPrefix+"*"))
	if err != nil {
		return err
	}
	for _, path := range left {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}
