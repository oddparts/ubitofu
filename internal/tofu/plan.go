// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package tofu

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	tfjson "github.com/hashicorp/terraform-json"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/value"
)

// Plan is what one refreshed plan says about every managed object.
type Plan struct {
	Changes []Change // sorted by address
	// What code may read besides resources: root data sources by address and
	// root variables by name. Sensitive ones are secret.
	Data, Variables map[string]value.Value
	Config          []byte // canonical JSON of configuration, when present
}

// Change is one object as last applied, as the code wants it and as it is now.
// A side on which the object does not exist is Null.
type Change struct {
	Address string
	Type    string
	Base    value.Value // state before the refresh
	Desired value.Value // the plan's result
	Live    value.Value // state after the refresh
	// Importing marks an object that is not in state yet, so Base is only the
	// import's own read.
	Importing bool
	ImportID  string
	Applies   bool // an apply of the plan would write or delete the object
	Actions   tfjson.Actions
}

// Deliberately says nothing about the cause, which can quote the document.
var errPlanJSON = errors.New("tofu show: unreadable plan JSON")

// decodePlan also returns the secret strings it hid, for cutting from errors.
func decodePlan(data []byte, schema Schema) (Plan, []string, error) {
	var doc tfjson.Plan
	doc.UseJSONNumber(true)
	if json.Unmarshal(data, &doc) != nil {
		return Plan{}, nil, errPlanJSON
	}
	// prior_state is not read: terraform-json decodes its numbers as float64.
	// A change's "before" is the same refreshed object.
	drift, err := managed(doc.ResourceDrift)
	if err != nil {
		return Plan{}, nil, err
	}
	changes, err := managed(doc.ResourceChanges)
	if err != nil {
		return Plan{}, nil, err
	}
	all := maps.Clone(drift)
	maps.Copy(all, changes)

	d := &decoder{}
	var plan Plan
	for _, address := range slices.Sorted(maps.Keys(all)) {
		block, ok := schema[all[address].Type]
		if !ok {
			return Plan{}, nil, fmt.Errorf("provider schema has no resource type %q", all[address].Type)
		}
		// One mask for every side: what any of them marks is hidden on all.
		secret := schemaMask(block)
		var base, desired, live, unknown any
		c := Change{Address: address, Type: all[address].Type}
		was, drifted := drift[address]
		if drifted {
			secret.add(was.Change.BeforeSensitive)
			secret.add(was.Change.AfterSensitive)
			live = was.Change.After
		}
		if now, ok := changes[address]; ok {
			secret.add(now.Change.BeforeSensitive)
			secret.add(now.Change.AfterSensitive)
			live, desired, unknown = now.Change.Before, now.Change.After, now.Change.AfterUnknown
			if now.Change.Importing != nil {
				c.Importing, c.ImportID = true, now.Change.Importing.ID
			}
			c.Applies, c.Actions = !now.Change.Actions.NoOp(), now.Change.Actions
		}
		base = live
		if drifted {
			base = was.Change.Before
		}
		m := masks{secret}
		c.Base, c.Desired, c.Live = d.side(base, m, nil), d.side(desired, m, unknown), d.side(live, m, nil)
		plan.Changes = append(plan.Changes, c)
	}
	// A sensitive input can reach tofu from a .tfvars file, not the environment.
	plan.Variables = map[string]value.Value{}
	if doc.Config != nil {
		if plan.Config, err = json.Marshal(doc.Config); err != nil {
			return Plan{}, nil, errPlanJSON
		}
		if doc.Config.RootModule != nil {
			for name, variable := range doc.Config.RootModule.Variables {
				if given, ok := doc.Variables[name]; ok {
					var m masks
					if variable.Sensitive {
						m = masks{everything}
					}
					plan.Variables[name] = d.side(given.Value, m, nil)
				}
			}
		}
	}
	if plan.Data, err = d.data(data); err != nil || d.invalid {
		return Plan{}, nil, errPlanJSON
	}
	return plan, d.secrets, nil
}

// data decodes the data sources in prior_state, which terraform-json would
// decode with float64 numbers.
func (d *decoder) data(plan []byte) (map[string]value.Value, error) {
	var doc struct {
		PriorState struct {
			Values struct {
				RootModule struct {
					Resources []struct {
						Address   string `json:"address"`
						Mode      string `json:"mode"`
						Values    any    `json:"values"`
						Sensitive any    `json:"sensitive_values"`
					} `json:"resources"`
				} `json:"root_module"`
			} `json:"values"`
		} `json:"prior_state"`
	}
	decoder := json.NewDecoder(bytes.NewReader(plan))
	decoder.UseNumber()
	if decoder.Decode(&doc) != nil {
		return nil, errPlanJSON
	}
	out := map[string]value.Value{}
	for _, r := range doc.PriorState.Values.RootModule.Resources {
		if r.Mode != string(tfjson.DataResourceMode) {
			continue
		}
		secret := &mask{}
		secret.add(r.Sensitive)
		out[r.Address] = d.side(r.Values, masks{secret}, nil)
	}
	return out, nil
}

// managed indexes the current objects of managed resources by address.
func managed(rows []*tfjson.ResourceChange) (map[string]*tfjson.ResourceChange, error) {
	out := map[string]*tfjson.ResourceChange{}
	for _, row := range rows {
		if row == nil || row.Change == nil {
			return nil, errPlanJSON
		}
		// A deposed object shares its replacement's address and is only to be destroyed.
		if row.Mode != tfjson.ManagedResourceMode || row.DeposedKey != "" {
			continue
		}
		if _, ok := out[row.Address]; ok {
			return nil, errPlanJSON
		}
		out[row.Address] = row
	}
	return out, nil
}

type decoder struct {
	secrets []string
	invalid bool
}

// side converts one side of a change. unknown is shaped like after_unknown.
func (d *decoder) side(v any, m masks, unknown any) value.Value {
	if unknown == true {
		return value.Unknown()
	}
	var out value.Value
	switch v := v.(type) {
	case nil:
		out = value.Null()
	case bool:
		out = value.FromCty(cty.BoolVal(v))
	case string:
		if m.all() {
			d.secrets = append(d.secrets, v)
		}
		out = value.FromCty(cty.StringVal(v))
	case json.Number:
		n, err := cty.ParseNumberVal(v.String())
		if err != nil {
			d.invalid = true
			return value.Unknown()
		}
		out = value.FromCty(n)
	case []any:
		unknowns, _ := unknown.([]any)
		elements := make([]value.Value, len(v))
		for i, element := range v {
			var u any
			if i < len(unknowns) {
				u = unknowns[i]
			}
			elements[i] = d.side(element, m.element(), u)
		}
		if len(v) == 0 && m.all() {
			return value.Unknown()
		}
		return value.List(elements...)
	case map[string]any:
		unknowns, _ := unknown.(map[string]any)
		members := map[string]value.Value{}
		for name, member := range v {
			members[name] = d.side(member, m.member(name), unknowns[name])
		}
		// JSON leaves out what is not known yet, and may leave out a secret.
		for name, u := range unknowns {
			if _, ok := members[name]; !ok && u == true {
				members[name] = value.Unknown()
			}
		}
		for _, one := range m {
			for name := range one.attrs {
				if _, ok := members[name]; !ok && m.member(name).all() {
					members[name] = value.Unknown()
				}
			}
		}
		if len(members) == 0 && m.all() {
			return value.Unknown()
		}
		return value.Object(members)
	default:
		d.invalid = true
		return value.Unknown()
	}
	// Only leaves are wrapped, so one withheld member does not change the rest.
	if m.all() {
		return value.Secret(out)
	}
	return out
}
