// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/base"
	"oddparts.dev/ubitofu/internal/controller"
	"oddparts.dev/ubitofu/internal/edit"
	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/module"
	"oddparts.dev/ubitofu/internal/policy"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

func put(t *testing.T, dir, name, text string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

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
		{"unifi_device", obj(map[string]string{"mac": "AA-BB"}), merge.Listed},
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

// The planned values can be the same while the plans do different things.
func TestASavedPlanMustActAsAFreshOne(t *testing.T) {
	object := func(id string) value.Value {
		return value.Object(map[string]value.Value{"id": value.FromCty(cty.StringVal(id))})
	}
	plan := func(id, importID string, actions ...tfjson.Action) tofu.Plan {
		return tofu.Plan{Changes: []tofu.Change{{
			Address: "random_pet.a", Type: "random_pet", Live: object(id), Desired: object("1"),
			ImportID: importID, Applies: true, Actions: actions,
		}}}
	}
	fresh := plan("1", "1", tfjson.ActionUpdate)
	for name, saved := range map[string]tofu.Plan{
		"replaces":        plan("1", "1", tfjson.ActionDelete, tfjson.ActionCreate),
		"imports another": plan("1", "2", tfjson.ActionUpdate),
		"another object":  plan("2", "1", tfjson.ActionUpdate),
	} {
		if got := outdated(emptyModule(t), nil, saved, fresh); len(got) != 1 || got[0].Reason != merge.PlanStale {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if got := outdated(emptyModule(t), nil, fresh, fresh); len(got) != 0 {
		t.Errorf("the same plan: %+v", got)
	}
}

// A value that only the apply gives can be the time, which is another one in each plan.
func TestATimeInASavedPlan(t *testing.T) {
	plan := tofu.Plan{Changes: []tofu.Change{{
		Address: "random_pet.a", Type: "random_pet", Live: value.Null(), Applies: true,
		Desired: value.Object(map[string]value.Value{"prefix": value.Unknown()}),
	}}}
	for call, want := range map[string]int{"timestamp()": 1, "uuid()": 0} {
		dir := t.TempDir()
		put(t, dir, "main.tf", "resource \"random_pet\" \"a\" {\n  prefix = "+call+"\n}\n")
		m, err := module.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := outdated(m, nil, plan, plan); len(got) != want {
			t.Errorf("%s: %+v", call, got)
		}
	}
}

func TestASavedPlanIsOfThisCode(t *testing.T) {
	const modules = `[{"Key":"","Dir":"."},{"Key":"a.b","Dir":"child"}]`
	for name, tt := range map[string]struct {
		snapshot map[string]string
		want     string
	}{
		"the same":      {map[string]string{"modules.json": modules, "m-/main.tf": "a = 1\n", "m-a.b/x.tf": "b = 1\n"}, ""},
		"another child": {map[string]string{"modules.json": modules, "m-/main.tf": "a = 1\n", "m-a.b/x.tf": "b = 2\n"}, "other code"},
		"a file less":   {map[string]string{"modules.json": modules, "m-a.b/x.tf": "b = 1\n"}, "other code"},
		"a file more":   {map[string]string{"modules.json": modules, "m-/main.tf": "a = 1\n", "m-/y.tf": "", "m-a.b/x.tf": "b = 1\n"}, "other code"},
		"no copy":       {nil, "does not say"},
	} {
		dir := t.TempDir()
		put(t, dir, "main.tf", "a = 1\n")
		put(t, dir, "child/x.tf", "b = 1\n")
		var plan bytes.Buffer
		archive := zip.NewWriter(&plan)
		for file, source := range tt.snapshot {
			w, err := archive.Create("tfconfig/" + file)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write([]byte(source))
		}
		if err := archive.Close(); err != nil {
			t.Fatal(err)
		}
		put(t, dir, "saved", plan.String())
		err := sameCode(filepath.Join(dir, "saved"), dir)
		if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	dir := t.TempDir()
	put(t, dir, "saved", "encrypted")
	if err := sameCode(filepath.Join(dir, "saved"), dir); err == nil {
		t.Error("a plan file that cannot be read passed")
	}
}

// UniFi keeps a record of every client it has seen, also without a fixed IP.
func TestACreateOfAClientUniFiKnows(t *testing.T) {
	inv := controller.Inventory{Records: []controller.Record{{Endpoint: "rest/user", ImportID: "00:00:5e:00:53:01"}}}
	for name, tt := range map[string]struct {
		mac    value.Value
		exists bool
	}{
		"known":   {value.FromCty(cty.StringVal("00-00-5E-00-53-01")), true},
		"new":     {value.FromCty(cty.StringVal("00:00:5e:00:53:02")), false},
		"not yet": {value.Unknown(), true},
	} {
		plan := tofu.Plan{Changes: []tofu.Change{{
			Address: "unifi_client.a", Type: "unifi_client", Base: value.Null(), Live: value.Null(),
			Desired: value.Object(map[string]value.Value{"mac": tt.mac}),
		}}}
		if got, _ := objects(newCode(emptyModule(t), nil, plan), plan, inv, "default"); got[0].Exists != tt.exists {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestAListHoldsAValueOnlyAnApplyGives(t *testing.T) {
	schema := tofu.Schema{"unifi_wan_sla": {Attributes: map[string]*tfjson.SchemaAttribute{
		"monitors": {Optional: true, AttributeNestedType: &tfjson.SchemaNestedAttributeType{
			NestingMode: tfjson.SchemaNestingModeList,
			Attributes:  map[string]*tfjson.SchemaAttribute{"target": {Optional: true}, "interval": {Optional: true, Computed: true}},
		}},
	}}}
	for member, want := range map[string]bool{"target": true, "interval": false} {
		change := tofu.Change{Type: "unifi_wan_sla", Desired: value.Object(map[string]value.Value{
			"monitors": value.List(value.Object(map[string]value.Value{member: value.Unknown()})),
		})}
		if got := newCode(emptyModule(t), schema, tofu.Plan{}).unresolved(change, nil); got["monitors"] != want {
			t.Errorf("%s: %v", member, got)
		}
	}
}

func parse(t *testing.T, code string) *module.Module {
	t.Helper()
	dir := t.TempDir()
	put(t, dir, "main.tf", code)
	m, err := module.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Adopting an object with a whole-compared list records the provider-read shape
// (including computed and null subfields) so the base entry spends after apply
// and a later UI edit captures without a false conflict.
func TestAdoptedWholeListMatchesStateAfterApply(t *testing.T) {
	str := func(s string) value.Value { return value.FromCty(cty.StringVal(s)) }
	num := func(n int64) value.Value { return value.FromCty(cty.NumberIntVal(n)) }
	monitor := func(id, target, domain value.Value) value.Value {
		return value.Object(map[string]value.Value{"monitor_id": id, "target": target, "domain": domain})
	}
	read := value.Object(map[string]value.Value{
		"id": str("sla1"), "name": str("alpha"),
		"monitors": value.List(monitor(num(1), str("192.0.2.1"), value.Null())),
	})
	written := value.Object(map[string]value.Value{
		"name":     str("alpha"),
		"monitors": value.List(value.Object(map[string]value.Value{"target": str("192.0.2.1")})),
	})
	unrec := merge.Unrecorded(read, written, nil)
	omitted := map[string]bool{}
	for _, p := range unrec {
		omitted[p] = true
	}
	var file base.File
	file.Adopt("unifi_wan_sla.alpha", unrec)
	for _, r := range merge.Adopted("unifi_wan_sla.alpha", read, nil, omitted) {
		file.Record(r.Address, r.Path, r.State, r.Live)
	}
	desired := value.Object(map[string]value.Value{
		"id": str("sla1"), "name": str("alpha"),
		"monitors": value.List(monitor(value.Unknown(), str("192.0.2.1"), value.Null())),
	})
	live := value.Object(map[string]value.Value{
		"id": str("sla1"), "name": str("alpha"),
		"monitors": value.List(monitor(num(1), str("192.0.2.9"), value.Null())),
	})
	res := merge.Decide(merge.Input{
		Base: &file,
		Objects: []merge.Object{{
			Change:  tofu.Change{Address: "unifi_wan_sla.alpha", Type: "unifi_wan_sla", Base: read, Desired: desired, Live: live},
			Type:    "unifi_wan_sla",
			Listing: merge.Listed,
			Omitted: map[string]bool{"id": true},
		}},
	})
	if len(res.Decisions) != 1 || res.Decisions[0].Kind != merge.Capture || res.Decisions[0].Path != "monitors" {
		t.Fatalf("want capture of monitors, got %+v", res.Decisions)
	}
}

// No plan shows a write-only secret, so only its variable tells whether an import
// would put back one that was changed in UniFi since.
func TestAWriteOnlySecretOfAPendingImport(t *testing.T) {
	secret := func(s string) value.Value { return value.Secret(value.FromCty(cty.StringVal(s))) }
	attributes := map[string]*tfjson.SchemaAttribute{"psk": {Optional: true, Sensitive: true}, "psk_wo": {Optional: true, WriteOnly: true}}
	schema := tofu.Schema{"unifi_x": {Attributes: map[string]*tfjson.SchemaAttribute{
		"psk": attributes["psk"], "psk_wo": attributes["psk_wo"],
		"vpn": {Optional: true, AttributeNestedType: &tfjson.SchemaNestedAttributeType{NestingMode: tfjson.SchemaNestingModeSingle, Attributes: attributes}},
	}}}
	for _, tt := range []struct {
		name, code string
		live       value.Value
		want       bool
	}{
		{"the same", "psk_wo = var.key", secret("first"), false},
		{"changed in UniFi", "psk_wo = var.key", secret("second"), true},
		{"withheld by UniFi", "psk_wo = var.key", value.Unknown(), true},
		{"not one variable", `psk_wo = "${var.key}!"`, secret("first"), true},
		{"not in the code", "", secret("second"), false},
		{"nested, the same", "vpn = { psk_wo = var.key }", secret("first"), false},
		{"nested, changed", "vpn = { psk_wo = var.key }", secret("second"), true},
	} {
		object := func(psk value.Value) value.Value {
			psks := map[string]value.Value{"psk": psk, "psk_wo": value.Unknown()}
			return value.Object(map[string]value.Value{"psk": psk, "psk_wo": value.Unknown(), "vpn": value.Object(psks)})
		}
		plan := tofu.Plan{Variables: map[string]value.Value{"key": secret("first")}, Changes: []tofu.Change{{
			Address: "unifi_x.a", Type: "unifi_x", Importing: true, Base: object(tt.live), Live: object(tt.live), Desired: object(value.Unknown()),
		}}}
		c := newCode(parse(t, "resource \"unifi_x\" \"a\" {\n  "+tt.code+"\n}\n"), schema, plan)
		managed, _ := objects(c, plan, controller.Inventory{}, "default")
		got := merge.Decide(merge.Input{Objects: managed}).Decisions
		if refused := slices.ContainsFunc(got, func(d merge.Decision) bool { return d.Reason == merge.SecretChanged }); refused != tt.want {
			t.Errorf("%s: %+v", tt.name, got)
		}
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

// A list without an element key is written whole, and its elements can hold what
// only the provider sets, such as the number of a WAN SLA monitor.
func TestListElementWithAComputedMember(t *testing.T) {
	const address = "unifi_x.a"
	dir := t.TempDir()
	code := "resource \"unifi_x\" \"a\" {\n  probes = [\n    {\n      target = \"t1\"\n    },\n  ]\n}\n"
	put(t, dir, "main.tf", code)
	m, err := module.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	probes := func(target string, id value.Value) value.Value {
		return value.List(value.Object(map[string]value.Value{"target": value.FromCty(cty.StringVal(target)), "probe_id": id}))
	}
	was, now := probes("t1", value.Unknown()), probes("t2", value.FromCty(cty.NumberIntVal(7)))
	c := newCode(m, tofu.Schema{"unifi_x": {Attributes: map[string]*tfjson.SchemaAttribute{
		"probes": {Required: true, AttributeNestedType: &tfjson.SchemaNestedAttributeType{
			NestingMode: tfjson.SchemaNestingModeList,
			Attributes: map[string]*tfjson.SchemaAttribute{
				"target": {AttributeType: cty.String, Required: true}, "probe_id": {AttributeType: cty.Number, Computed: true},
			},
		}},
	}}}, tofu.Plan{Changes: []tofu.Change{{Address: address, Type: "unifi_x"}}})
	c.steps[address] = map[string][]edit.Step{"probes": {{Name: "probes"}}}
	editor, refused := c.edit([]merge.Decision{{Kind: merge.Capture, Address: address, Path: "probes", Old: was, New: now}})
	if len(refused) > 0 {
		t.Fatal(refused[0].Why)
	}
	if got, want := string(editor.Files()["main.tf"]), strings.Replace(code, "t1", "t2", 1); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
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
