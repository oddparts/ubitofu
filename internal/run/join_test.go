// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/controller"
	"oddparts.dev/ubitofu/internal/edit"
	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/module"
	"oddparts.dev/ubitofu/internal/policy"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

func TestListing(t *testing.T) {
	inv := controller.Inventory{
		Records: []controller.Record{
			{Type: "unifi_radius_user", Endpoint: "rest/account", ImportID: "a1"},
			{Type: "unifi_device", Endpoint: "stat/device", ImportID: "aa:bb"},
			{Type: "unifi_wireguard_peer", Endpoint: "v2/api/site/{site}/wireguard/{network_id}/users", ImportID: "n1:p1"},
		},
		NotServed: []string{"unifi_wlan"},
	}
	obj := func(members map[string]string) value.Value {
		out := map[string]value.Value{}
		for name, s := range members {
			out[name] = value.FromCty(cty.StringVal(s))
		}
		return value.Object(out)
	}
	for _, tt := range []struct {
		typ  string
		obj  value.Value
		want merge.Listing
	}{
		{"unifi_account", obj(map[string]string{"id": "a1"}), merge.Listed}, // one collection, two types
		{"unifi_radius_user", obj(map[string]string{"id": "a2"}), merge.NotListed},
		{"unifi_radius_user", obj(map[string]string{"id": "a2", "site": "other"}), merge.ListingIncomplete},
		{"unifi_radius_user", obj(nil), merge.ListingIncomplete},
		{"unifi_radius_user", value.Null(), merge.ListingIncomplete},
		{"unifi_device", obj(map[string]string{"mac": "AA:BB"}), merge.Listed},
		{"unifi_wlan", obj(map[string]string{"id": "w1"}), merge.ListingIncomplete},
		{"unifi_wireguard_peer", obj(map[string]string{"network_id": "n1", "id": "p1"}), merge.Listed},
		{"unifi_wireguard_peer", obj(map[string]string{"id": "p1"}), merge.ListingIncomplete},
		{"unifi_bgp", obj(nil), merge.NotListed},
		{"unifi_firewall_policy_order", obj(map[string]string{"id": "z1:z2"}), merge.ListingIncomplete},
	} {
		p, _ := policy.For(tt.typ)
		if got := listing(p, inv, tt.obj, "default"); got != tt.want {
			t.Errorf("%s %v: %v, want %v", tt.typ, tt.obj, got, tt.want)
		}
	}
}

// A type the policy does not know is never taken for deleted.
func TestUnknownTypeIsNotListed(t *testing.T) {
	c := newCode(emptyModule(t), nil, tofu.Plan{})
	plan := tofu.Plan{Changes: []tofu.Change{{
		Address: "unifi_new_thing.a", Type: "unifi_new_thing",
		Base: value.Object(nil), Desired: value.Object(nil), Live: value.Null(),
	}, {
		Address: "unifi_bgp.a", Type: "unifi_bgp",
		Base: value.Object(nil), Desired: value.Object(nil), Live: value.Null(),
	}}}
	got, _ := objects(c, plan, controller.Inventory{}, "default")
	if len(got) != 2 || got[0].Listing != merge.ListingIncomplete || got[0].AskOnDelete || !got[1].AskOnDelete {
		t.Errorf("%+v", got)
	}
}

func TestWhatOnlyTheProviderSetsIsDropped(t *testing.T) {
	block := &tfjson.SchemaBlock{
		Attributes: map[string]*tfjson.SchemaAttribute{
			"state": {AttributeType: cty.String, Computed: true},
			"tags":  {AttributeType: cty.Set(cty.String), Optional: true, Computed: true},
		},
	}
	c := newCode(emptyModule(t), tofu.Schema{"unifi_x": block}, tofu.Plan{
		Changes: []tofu.Change{{Address: "unifi_x.a", Type: "unifi_x"}},
	})
	c.steps["unifi_x.a"] = map[string][]edit.Step{"state": {{Name: "state"}}, "tags": {{Name: "tags"}}}
	result := merge.Result{
		Decisions: []merge.Decision{
			{Kind: merge.Capture, Address: "unifi_x.a", Path: "state"},
			{Kind: merge.Capture, Address: "unifi_x.a", Path: "tags"},
			{Kind: merge.Info, Address: "unifi_x.a", Path: "state"},
			{Kind: merge.Attention, Address: "unifi_x.a", Path: "state"},
		},
		Records: []merge.Record{{Address: "unifi_x.a", Path: "state"}, {Address: "unifi_x.a", Path: "tags"}},
	}
	c.dropProviderOnly(&result)
	if len(result.Decisions) != 2 || result.Decisions[0].Path != "tags" || result.Decisions[1].Kind != merge.Attention ||
		len(result.Records) != 1 {
		t.Errorf("%+v", result)
	}
	if _, set := schemaAt(block, c.steps["unifi_x.a"]["tags"]); !set {
		t.Error("a set attribute is compared as a list")
	}
}

func emptyModule(t *testing.T) *module.Module {
	t.Helper()
	m, err := module.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return m
}
