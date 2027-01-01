// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"context"
	"fmt"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"oddparts.dev/ubitofu/internal/controller"
	"oddparts.dev/ubitofu/internal/edit"
	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/policy"
	"oddparts.dev/ubitofu/internal/render"
	"oddparts.dev/ubitofu/internal/report"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

// adopt has the provider read the new objects, appends their blocks to the
// editor and puts what happened in the report. It returns what to record, and by
// address the settings that cannot be.
func (c *code) adopt(ctx context.Context, runner *tofu.Runner, editor *edit.Editor, plan tofu.Plan,
	inv controller.Inventory, site string, decisions []merge.Decision, rep *report.Report,
) ([]merge.Record, map[string][]string, error) {
	found := map[[2]string]merge.Decision{}
	var order [][2]string
	for _, d := range decisions {
		if d.Kind == merge.Adopt {
			k := [2]string{d.Type, d.ImportID}
			found[k], order = d, append(order, k)
		} else {
			rep.Decisions = append(rep.Decisions, d)
		}
	}
	if len(order) == 0 {
		return nil, nil, nil
	}
	refuse := func(typ, id, why string) {
		rep.Refused = append(rep.Refused, report.Refused{
			Type: typ, ImportID: id, Reason: report.ImportRefused, Refusal: edit.Refusal{Why: why},
		})
	}

	// The labels of these imports are only for this plan; render chooses its own. A
	// plan that fails does not say what it imported, so none may be in use.
	taken := map[string]bool{}
	for _, change := range plan.Changes {
		taken[change.Address] = true
	}
	for address := range c.m.Resources {
		taken[address] = true
	}
	for _, i := range c.m.Imports {
		taken[i.To] = true
	}
	var imports []tofu.Import
	of := map[string][2]string{}
	n := 0
	for _, k := range order {
		if c.schema[k[0]] == nil {
			refuse(k[0], k[1], "the provider has no such resource type")
			continue
		}
		address := ""
		for address == "" || taken[address] {
			address = fmt.Sprintf("%s.ubitofu_new_%d", k[0], n)
			n++
		}
		imports, of[address] = append(imports, tofu.Import{Address: address, ID: k[1]}), k
	}
	reads, err := runner.ReadImports(ctx, c.schema, imports)
	if err != nil {
		return nil, nil, err
	}
	names := map[[2]string]string{}
	for _, r := range inv.Records {
		names[[2]string{r.Type, r.ImportID}] = r.Name
	}
	read := map[[2]string]value.Value{}
	in := render.Input{Module: c.m, Schema: c.schema}
	for _, i := range imports {
		k := of[i.Address]
		p, _ := policy.For(k[0])
		if r := reads[i.Address]; r.Refused != "" {
			refuse(k[0], k[1], r.Refused)
		} else if from := text(r.Values, "site"); from != "" && from != site || fold(p, importID(p, r.Values, site)) != fold(p, k[1]) {
			refuse(k[0], k[1], "the provider read another object under this id; check that it uses the same site as ubitofu")
		} else {
			read[k] = r.Values
			in.Objects = append(in.Objects, render.Object{Type: k[0], ImportID: k[1], Name: names[k], Read: r.Values})
		}
	}
	// An object deleted in UniFi has no live id, so nothing new refers to it.
	for _, change := range plan.Changes {
		if id := text(change.Live, "id"); id != "" {
			in.Known = append(in.Known, render.Known{Address: change.Address, ID: id})
		}
	}
	for address, v := range plan.Data {
		if id := text(v, "id"); id != "" {
			in.Known = append(in.Known, render.Known{Address: address, ID: id})
		}
	}

	out := render.Render(in)
	for _, f := range out.Files {
		if no := editor.Append(f.Name, f.Blocks); no != nil {
			return nil, nil, fmt.Errorf("adding new objects: %w", no)
		}
	}
	for _, no := range out.Refused {
		refuse(no.Type, no.ImportID, no.Why)
	}
	var records []merge.Record
	unrecorded := map[string][]string{}
	files := editor.Files()
	for _, a := range out.Added {
		k := [2]string{a.Type, a.ImportID}
		d := found[k]
		d.Address = a.Address
		found[k] = d
		p, _ := policy.For(a.Type)
		unrec := merge.Unrecorded(read[k], a.Written, p.ElementKeys)
		unrecorded[a.Address] = unrec
		omitted := make(map[string]bool, len(unrec))
		for _, path := range unrec {
			omitted[path] = true
		}
		records = append(records, merge.Adopted(a.Address, read[k], p.ElementKeys, omitted)...)
		o := report.Object{Name: a.Written.Members()["name"]}
		o.File, o.Line = declaredAt(files, a.Address)
		rep.Objects[a.Address] = o
	}
	// A refused object's decision still says what type it is.
	for _, k := range order {
		rep.Decisions = append(rep.Decisions, found[k])
	}
	for _, w := range out.Withheld {
		rep.Decisions = append(rep.Decisions, merge.Decision{
			Kind: merge.Info, Reason: merge.SecretWithheld, Address: w.Address, Type: w.Type, Path: w.Path,
		})
	}
	for _, v := range out.Variables {
		rep.Variables = append(rep.Variables, report.Variable{Address: v.Address, Path: v.Path, Name: v.Name})
	}
	return records, unrecorded, nil
}

// declaredAt is where one of the new files declares a resource.
func declaredAt(files map[string][]byte, address string) (string, int) {
	for name, source := range files {
		f, diags := hclsyntax.ParseConfig(source, name, hcl.InitialPos)
		if diags.HasErrors() {
			continue // the parse check reports it
		}
		body, _ := f.Body.(*hclsyntax.Body)
		for _, b := range body.Blocks {
			if b.Type == "resource" && len(b.Labels) == 2 && b.Labels[0]+"."+b.Labels[1] == address {
				return name, b.DefRange().Start.Line
			}
		}
	}
	return "", 0
}
