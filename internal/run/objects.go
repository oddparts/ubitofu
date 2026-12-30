// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/controller"
	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/policy"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

// The one key attribute that the controller spells differently.
var rawKey = map[[2]string]string{{"unifi_dns_record", "name"}: "key"}

// objects joins the plan with the controller's listing and the module: what
// merge needs for each managed object, and every record nothing owns.
func objects(c *code, plan tofu.Plan, inv controller.Inventory, site string) ([]merge.Object, []merge.UnmanagedObject) {
	var managed []merge.Object
	owned := map[[2]string]bool{}
	for _, change := range plan.Changes {
		// Another provider's drift is not UniFi's to write.
		if !strings.HasPrefix(change.Type, "unifi_") {
			continue
		}
		p, known := policy.For(change.Type)
		o := merge.Object{
			Change: change, Type: change.Type, AskOnDelete: p.Deletion == policy.Ask, NoCreate: p.NoCreate,
			Keys: p.ElementKeys,
		}
		o.Omitted, o.Ignored = c.settings(change, p.ElementKeys)
		o.Unresolved = c.unresolved(change, p.ElementKeys)
		o.Unproven = c.unproven(change, p.ElementKeys)
		now := change.Live
		if now.Kind() == value.KindNull {
			now = change.Base
		}
		if known {
			o.Key = key(p, func(name string) string { return text(now, name) })
			for _, side := range []value.Value{change.Base, change.Live} {
				if id := importID(p, side, site); id != "" {
					owned[[2]string{p.Endpoint, fold(p, id)}] = true
				}
			}
			o.Listing = listing(p, inv, now, site)
			// The provider's create takes over the record UniFi keeps of a client it has seen.
			if now.Kind() == value.KindNull && p.ImportID == "{mac}" {
				o.Exists = listing(p, inv, change.Desired, site) != merge.NotListed
			}
		}
		managed = append(managed, o)
	}

	// An import block owns its object even if the plan's read lacks its id.
	for _, i := range c.m.Imports {
		typ, _, _ := strings.Cut(i.To, ".")
		if p, known := policy.For(typ); known && i.Block != nil {
			if a := i.Block.Body.Attributes["id"]; a != nil {
				if v, diags := a.Expr.Value(c.eval); !diags.HasErrors() && v.IsKnown() && !v.IsNull() && v.Type() == cty.String {
					owned[[2]string{p.Endpoint, fold(p, v.AsString())}] = true
				}
			}
		}
	}

	var unmanaged []merge.UnmanagedObject
	for _, record := range inv.Records {
		p, known := policy.For(record.Type)
		if !known || owned[[2]string{p.Endpoint, fold(p, record.ImportID)}] {
			continue
		}
		var fields map[string]any
		_ = json.Unmarshal(record.Raw, &fields) // the settings record is a list, and has no key
		unmanaged = append(unmanaged, merge.UnmanagedObject{
			Type: record.Type, ImportID: record.ImportID, Adopt: record.Adopt,
			Key: key(p, func(name string) string {
				if raw := rawKey[[2]string{p.Type, name}]; raw != "" {
					name = raw
				}
				s, _ := fields[name].(string)
				return s
			}),
		})
	}
	return managed, unmanaged
}

// listing is what the controller's read proves about an object. Anything that
// cannot be looked up proves nothing, so it is never deleted.
func listing(p policy.Policy, inv controller.Inventory, object value.Value, site string) merge.Listing {
	id := importID(p, object, site)
	// Only one site was listed.
	other := p.Type != "unifi_site" && text(object, "site") != "" && text(object, "site") != site
	// The policies hold an order, so no record of its own can be missing.
	order := p.Type == "unifi_firewall_policy_order"
	if id == "" || other || order || slices.Contains(inv.NotServed, p.Type) {
		return merge.ListingIncomplete
	}
	if slices.ContainsFunc(inv.Records, func(r controller.Record) bool {
		return r.Endpoint == p.Endpoint && fold(p, r.ImportID) == fold(p, id)
	}) {
		return merge.Listed
	}
	if inv.Unread[p.Type] != "" {
		return merge.ListingIncomplete
	}
	return merge.NotListed
}

// importID is the id the controller lists a managed object under, or "".
func importID(p policy.Policy, object value.Value, site string) string {
	if object.Kind() != value.KindObject {
		return ""
	}
	switch p.ImportID {
	case "{site}":
		if s := text(object, "site"); s != "" {
			return s
		}
		return site
	case "{mac}":
		return text(object, "mac")
	case "{network_id}:{id}":
		network, id := text(object, "network_id"), text(object, "id")
		if network == "" || id == "" {
			return ""
		}
		return network + ":" + id
	}
	return text(object, "id")
}

// fold makes ids comparable: a hand-written MAC may have capitals and dashes.
func fold(p policy.Policy, id string) string {
	if p.ImportID == "{mac}" {
		return strings.ToLower(strings.ReplaceAll(id, "-", ":"))
	}
	return id
}

// key is the natural key of an object, or "" if any part cannot be read.
func key(p policy.Policy, read func(string) string) string {
	var parts []string
	for _, name := range p.Key {
		s := read(name)
		if s == "" {
			return ""
		}
		if name == "mac" || name == "device_mac" {
			s = strings.ToLower(s)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "\x00")
}

// text is the string member of object, or "" for anything else, secrets included.
func text(object value.Value, name string) string {
	v, ok := object.Members()[name].Cty()
	if !ok || v.IsNull() || v.Type() != cty.String {
		return ""
	}
	return v.AsString()
}
