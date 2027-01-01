// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package render

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	tfjson "github.com/hashicorp/terraform-json"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/edit"
	"oddparts.dev/ubitofu/internal/module"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

type attr = tfjson.SchemaAttribute

var (
	stringList = cty.List(cty.String)
	computed   = &attr{AttributeType: cty.String, Computed: true}
)

func required(t cty.Type) *attr { return &attr{AttributeType: t, Required: true} }
func optional(t cty.Type) *attr { return &attr{AttributeType: t, Optional: true} }
func both(t cty.Type) *attr     { return &attr{AttributeType: t, Optional: true, Computed: true} }

func secret(a *attr) *attr { a.Sensitive = true; return a }

func nested(mode tfjson.SchemaNestingMode, a attr, members map[string]*attr) *attr {
	a.AttributeNestedType = &tfjson.SchemaNestedAttributeType{NestingMode: mode, Attributes: members}
	return &a
}

const single, listOf, mapOf = tfjson.SchemaNestingModeSingle, tfjson.SchemaNestingModeList, tfjson.SchemaNestingModeMap

var schema = tofu.Schema{
	"unifi_network": {Attributes: map[string]*attr{
		"id": computed, "created": computed, "name": required(cty.String), "vlan": optional(cty.Number),
		"site": both(cty.String), "note": optional(cty.String), "firewall_zone_id": both(cty.String),
		"subnet": both(cty.String), "parent_id": optional(cty.String), "enabled": both(cty.Bool),
		"dns": both(stringList), "tags": optional(cty.Map(cty.String)),
		"dhcp": nested(single, attr{Optional: true, Computed: true}, map[string]*attr{
			"start": both(cty.String), "server_id": optional(cty.String), "leases": computed,
		}),
		"shape": optional(cty.Object(map[string]cty.Type{"a": cty.String, "b": cty.Number})),
	}},
	"unifi_firewall_zone": {Attributes: map[string]*attr{
		"id": computed, "name": required(cty.String), "network_ids": optional(cty.Set(cty.String)),
	}},
	"unifi_wlan": {Attributes: map[string]*attr{
		"id": computed, "name": required(cty.String), "network_id": optional(cty.String),
		"passphrase":            secret(optional(cty.String)),
		"passphrase_wo":         {AttributeType: cty.String, Optional: true, Sensitive: true, WriteOnly: true},
		"passphrase_wo_version": optional(cty.Number),
	}},
	"unifi_radius_profile": {
		Attributes: map[string]*attr{
			"id": computed, "name": required(cty.String),
			"token": secret(both(cty.String)), "password": secret(optional(cty.String)),
			"key": required(cty.String), "keys": secret(both(stringList)),
			"auth_server": nested(listOf, attr{Optional: true}, map[string]*attr{
				"ip": required(cty.String), "secret": secret(required(cty.String)),
			}),
			"by_name": nested(mapOf, attr{Optional: true}, map[string]*attr{"psk": secret(optional(cty.String))}),
		},
		NestedBlocks: map[string]*tfjson.SchemaBlockType{
			"rule": {NestingMode: listOf, Block: &tfjson.SchemaBlock{Attributes: map[string]*attr{
				"port": optional(cty.Number), "secret": secret(optional(cty.String)),
			}}},
			"limit":  {NestingMode: single, Block: &tfjson.SchemaBlock{Attributes: map[string]*attr{"up": optional(cty.Number)}}},
			"labels": {NestingMode: mapOf, Block: &tfjson.SchemaBlock{Attributes: map[string]*attr{"v": optional(cty.String)}}},
		},
	},
}

// val builds a value from Go literals; a value.Value stays as it is.
func val(x any) value.Value {
	switch x := x.(type) {
	case value.Value:
		return x
	case nil:
		return value.Null()
	case string:
		return value.FromCty(cty.StringVal(x))
	case int:
		return value.FromCty(cty.NumberIntVal(int64(x)))
	case bool:
		return value.FromCty(cty.BoolVal(x))
	case []any:
		out := make([]value.Value, len(x))
		for i, v := range x {
			out[i] = val(v)
		}
		return value.List(out...)
	case map[string]any:
		out := map[string]value.Value{}
		for k, v := range x {
			out[k] = val(v)
		}
		return value.Object(out)
	}
	panic(x)
}

type (
	m = map[string]any
	l = []any
)

func object(typ, id, name string, read m) Object {
	read["id"] = id
	if _, ok := read["name"]; !ok {
		read["name"] = name
	}
	return Object{Type: typ, ImportID: "imp-" + id, Name: name, Read: val(read)}
}

// id is a controller object id.
func id(n int) string { return fmt.Sprintf("65f000000000000000000%03d", n) }

func load(t testing.TB, files map[string]string) *module.Module {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mod, err := module.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return mod
}

// render also checks what every output must satisfy.
func render(t testing.TB, in Input) (Result, map[string]string) {
	t.Helper()
	if in.Module == nil {
		in.Module = load(t, nil)
	}
	if in.Schema == nil {
		in.Schema = schema
	}
	got := Render(in)
	files := map[string]string{}
	e := edit.New(in.Module, nil)
	for _, f := range got.Files {
		files[f.Name] = string(f.Blocks)
		if _, diags := hclsyntax.ParseConfig(f.Blocks, f.Name, hcl.InitialPos); diags.HasErrors() {
			t.Fatalf("%s does not parse: %s\n%s", f.Name, diags, f.Blocks)
		}
		if formatted := hclwrite.Format(f.Blocks); !bytes.Equal(formatted, f.Blocks) {
			t.Fatalf("%s is not formatted:\n%s\nwant:\n%s", f.Name, f.Blocks, formatted)
		}
		if no := e.Append(f.Name, f.Blocks); no != nil {
			t.Fatal(no)
		}
	}
	roundTrip(t, in, got)
	return got, files
}

// roundTrip evaluates the written code: it must give Written, and Written must
// hold only what the provider read.
func roundTrip(t testing.TB, in Input, got Result) {
	t.Helper()
	types := map[string]map[string]cty.Value{}
	read := map[string]value.Value{}
	set := func(address, v string) {
		typ, label, _ := strings.Cut(address, ".")
		if types[typ] == nil {
			types[typ] = map[string]cty.Value{}
		}
		types[typ][label] = cty.ObjectVal(map[string]cty.Value{"id": cty.StringVal(v)})
	}
	for _, k := range in.Known {
		if !strings.HasPrefix(k.Address, "data.") {
			set(k.Address, k.ID)
		}
	}
	for _, a := range got.Added {
		for _, o := range in.Objects {
			if o.Type == a.Type && o.ImportID == a.ImportID {
				read[a.Address] = o.Read
			}
		}
		s, _ := read[a.Address].Members()["id"].Text()
		set(a.Address, s)
	}
	vars := map[string]cty.Value{}
	for _, v := range got.Variables {
		vars[v.Name] = cty.StringVal(fromVariable)
	}
	ctx := &hcl.EvalContext{Variables: map[string]cty.Value{"var": cty.ObjectVal(vars)}}
	for typ, labels := range types {
		ctx.Variables[typ] = cty.ObjectVal(labels)
	}
	for _, k := range in.Known {
		if parts := strings.Split(k.Address, "."); parts[0] == "data" {
			ctx.Variables["data"] = cty.ObjectVal(map[string]cty.Value{parts[1]: cty.ObjectVal(map[string]cty.Value{
				parts[2]: cty.ObjectVal(map[string]cty.Value{"id": cty.StringVal(k.ID)}),
			})})
		}
	}
	written := map[string]value.Value{}
	for _, a := range got.Added {
		written[a.Address] = a.Written
		subset(t, a.Address, a.Written, read[a.Address])
	}
	resources := 0
	for _, f := range got.Files {
		for _, b := range blocks(t, f.Blocks) {
			if b.Type == "resource" {
				resources++
				address := b.Labels[0] + "." + b.Labels[1]
				sameAs(t, address, written[address], evaluate(t, ctx, b.Body, in.Schema[b.Labels[0]]))
			}
		}
	}
	if resources != len(got.Added) {
		t.Fatalf("%d resource blocks for %d added objects", resources, len(got.Added))
	}
}

const fromVariable = "from-variable"

func evaluate(t testing.TB, ctx *hcl.EvalContext, body *hclsyntax.Body, s *tfjson.SchemaBlock) value.Value {
	t.Helper()
	out := map[string]value.Value{}
	for name, a := range body.Attributes {
		v, diags := a.Expr.Value(ctx)
		if diags.HasErrors() {
			t.Fatal(diags)
		}
		out[name] = value.FromCty(v)
	}
	lists, byKey := map[string][]value.Value{}, map[string]map[string]value.Value{}
	for _, b := range body.Blocks {
		nested := s.NestedBlocks[b.Type]
		v := evaluate(t, ctx, b.Body, nested.Block)
		switch nested.NestingMode {
		case listOf:
			lists[b.Type] = append(lists[b.Type], v)
		case mapOf:
			if byKey[b.Type] == nil {
				byKey[b.Type] = map[string]value.Value{}
			}
			byKey[b.Type][b.Labels[0]] = v
		default:
			out[b.Type] = v
		}
	}
	for name, v := range lists {
		out[name] = value.List(v...)
	}
	for name, v := range byKey {
		out[name] = value.Object(v)
	}
	return value.Object(out)
}

// sameAs allows the code more than Written only where it reads a variable.
func sameAs(t testing.TB, at string, written, code value.Value) {
	t.Helper()
	switch written.Kind() {
	case value.KindObject:
		w, c := written.Members(), code.Members()
		for name := range w {
			if _, ok := c[name]; !ok {
				// An empty list of blocks has no text.
				if w[name].Kind() == value.KindList && len(w[name].Elements()) == 0 {
					continue
				}
				t.Fatalf("%s.%s is not in the code", at, name)
			}
			sameAs(t, at+"."+name, w[name], c[name])
		}
		for name := range c {
			if s, _ := c[name].Text(); w[name].Kind() == value.KindUnknown && s != fromVariable && !strings.HasSuffix(name, "_wo_version") {
				t.Fatalf("%s.%s is in the code but not in Written", at, name)
			}
		}
	case value.KindList:
		w, c := written.Elements(), code.Elements()
		if len(w) != len(c) {
			t.Fatalf("%s has %d elements, want %d", at, len(c), len(w))
		}
		for i := range w {
			sameAs(t, fmt.Sprintf("%s[%d]", at, i), w[i], c[i])
		}
	default:
		if s, _ := code.Text(); !value.Equal(written, code) && s != fromVariable {
			t.Fatalf("%s: code gives %s, want %s", at, code, written)
		}
	}
}

func subset(t testing.TB, at string, written, read value.Value) {
	t.Helper()
	switch written.Kind() {
	case value.KindObject:
		for name, member := range written.Members() {
			have, ok := read.Members()[name]
			if !ok {
				have = value.Null()
			}
			subset(t, at+"."+name, member, have)
		}
	case value.KindList:
		if len(written.Elements()) != len(read.Elements()) {
			t.Fatalf("%s has a different length from the read", at)
		}
		for i, element := range written.Elements() {
			subset(t, fmt.Sprintf("%s[%d]", at, i), element, read.Elements()[i])
		}
	case value.KindUnknown: // read from a variable
	case value.KindNull:
		if k := read.Kind(); k != value.KindNull && k != value.KindSecret && k != value.KindUnknown {
			t.Fatalf("%s lost its value", at)
		}
	default:
		if !value.Equal(written, read) {
			t.Fatalf("%s: written %s, read %s", at, written, read)
		}
	}
}

// blocks parses what render wrote.
func blocks(t testing.TB, text []byte) []*hclsyntax.Block {
	t.Helper()
	parsed, diags := hclsyntax.ParseConfig(text, "", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	body, ok := parsed.Body.(*hclsyntax.Body)
	if !ok {
		t.Fatal("not native HCL")
	}
	return body.Blocks
}

func golden(t *testing.T, got map[string]string, want map[string]string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		for _, name := range slices.Sorted(maps.Keys(got)) {
			t.Logf("-- %s --\n%s", name, got[name])
		}
		t.Fatalf("files %v differ", slices.Sorted(maps.Keys(got)))
	}
}

func TestRender(t *testing.T) {
	mod := load(t, map[string]string{
		"net.tf":  "resource \"unifi_network\" \"lan\" {\n  name = \"LAN\"\n}\n",
		"data.tf": "data \"unifi_network\" \"wan\" {\n  name = \"WAN\"\n}\n",
	})
	got, files := render(t, Input{
		Module: mod,
		Known: []Known{
			{"unifi_network.lan", id(1)},
			{"data.unifi_network.wan", id(2)},
		},
		Objects: []Object{
			object("unifi_wlan", id(30), "Guest Wi-Fi", m{"network_id": id(10), "passphrase": value.Secret(val("hunter22")), "passphrase_wo": nil}),
			object("unifi_firewall_zone", id(20), "IoT", m{"network_ids": l{id(10), id(1), id(2), id(99)}}),
			object("unifi_network", id(10), "LAN", m{
				"created": "yesterday", "vlan": 20, "site": "default", "note": id(1), "firewall_zone_id": id(20),
				"subnet": "", "parent_id": "", "enabled": false, "dns": l{}, "tags": m{"for": "${a}", "a b": "%{b}"},
				"dhcp":  m{"start": "10.0.0.2", "server_id": id(1), "leases": "3"},
				"shape": m{"a": "x"},
			}),
		},
	})
	golden(t, files, map[string]string{
		"unifi-variables.tf": `variable "wlan_guest_wi_fi_psk" {
  type      = string
  sensitive = true
}
`,
		"net.tf": `import {
  to = unifi_network.lan_2
  id = "imp-65f000000000000000000010"
}

resource "unifi_network" "lan_2" {
  dhcp = {
    server_id = unifi_network.lan.id
    start     = "10.0.0.2"
  }
  enabled          = false
  firewall_zone_id = "65f000000000000000000020"
  name             = "LAN"
  note             = "65f000000000000000000001"
  parent_id        = ""
  shape = {
    a = "x"
    b = null
  }
  site = "default"
  tags = {
    "a b" = "%%{b}"
    "for" = "$${a}"
  }
  vlan = 20
}
`,
		"reconciled_new.tf": `import {
  to = unifi_firewall_zone.iot
  id = "imp-65f000000000000000000020"
}

resource "unifi_firewall_zone" "iot" {
  name        = "IoT"
  network_ids = [unifi_network.lan_2.id, unifi_network.lan.id, data.unifi_network.wan.id, "65f000000000000000000099"]
}

import {
  to = unifi_wlan.guest_wi_fi
  id = "imp-65f000000000000000000030"
}

resource "unifi_wlan" "guest_wi_fi" {
  name                  = "Guest Wi-Fi"
  network_id            = unifi_network.lan_2.id
  passphrase_wo         = var.wlan_guest_wi_fi_psk
  passphrase_wo_version = 1
}
`,
	})
	want := []Variable{{"wlan_guest_wi_fi_psk", "unifi_wlan.guest_wi_fi", "passphrase"}}
	if !slices.Equal(got.Variables, want) || len(got.Refused) != 0 {
		t.Fatalf("variables %v, refused %v", got.Variables, got.Refused)
	}
}

func TestSecrets(t *testing.T) {
	const canary = "CANARY-s3cret"
	read := m{
		// A plain string where the schema says secret must not get through either.
		"token": canary, "password": value.Secret(val(canary)), "key": canary,
		"keys":        l{canary},
		"auth_server": l{m{"ip": "10.0.0.1", "secret": canary}, m{"ip": "10.0.0.2", "secret": value.Unknown()}},
		"by_name":     m{"office": m{"psk": canary}},
		"rule":        l{m{"port": 1, "secret": canary}, m{"port": 2, "secret": value.Unknown()}},
		"labels":      m{"a": m{"v": value.Secret(val(canary))}},
	}
	mod := load(t, map[string]string{"v.tf": "variable \"radius_profile_corp_password\" {\n  type = string\n}\n"})
	in := Input{
		Module:  mod,
		Objects: []Object{object("unifi_radius_profile", id(1), "corp", read)},
		Secrets: map[string]map[string]bool{"unifi_radius_profile": {"key": true}},
	}
	got, files := render(t, in)
	all := fmt.Sprintf("%v %+v %#v", files, got, got)
	for _, a := range got.Added {
		all += a.Written.String()
	}
	if strings.Contains(all, "CANARY") || strings.Contains(all, "s3cret") {
		t.Fatalf("a secret got out: %s", all)
	}
	golden(t, files, map[string]string{
		"unifi-variables.tf": `variable "radius_profile_corp_auth_server_0_secret" {
  type      = string
  sensitive = true
}

variable "radius_profile_corp_auth_server_1_secret" {
  type      = string
  sensitive = true
}

variable "radius_profile_corp_by_name_office_psk" {
  type      = string
  sensitive = true
}

variable "radius_profile_corp_key" {
  type      = string
  sensitive = true
}

variable "radius_profile_corp_labels_a_v" {
  type      = string
  sensitive = true
}

variable "radius_profile_corp_rule_0_secret" {
  type      = string
  sensitive = true
}
`,
		"reconciled_new.tf": `import {
  to = unifi_radius_profile.corp
  id = "imp-65f000000000000000000001"
}

resource "unifi_radius_profile" "corp" {
  auth_server = [{
    ip     = "10.0.0.1"
    secret = var.radius_profile_corp_auth_server_0_secret
    }, {
    ip     = "10.0.0.2"
    secret = var.radius_profile_corp_auth_server_1_secret
  }]
  by_name = {
    office = {
      psk = var.radius_profile_corp_by_name_office_psk
    }
  }
  key      = var.radius_profile_corp_key
  name     = "corp"
  password = var.radius_profile_corp_password
  labels "a" {
    v = var.radius_profile_corp_labels_a_v
  }
  rule {
    port   = 1
    secret = var.radius_profile_corp_rule_0_secret
  }
  rule {
    port = 2
  }
}
`,
	})
	if len(got.Variables) != 7 {
		t.Fatalf("variables %v", got.Variables)
	}

	// A named path inside a plain object type is hidden too.
	net := object("unifi_network", id(2), "n", m{"shape": m{"a": canary, "b": 1}})
	got, files = render(t, Input{Objects: []Object{net}, Secrets: map[string]map[string]bool{"unifi_network": {"shape.a": true}}})
	if text := fmt.Sprint(files, got.Added[0].Written); strings.Contains(text, "CANARY") || !strings.Contains(text, "var.network_n_shape_a") {
		t.Fatal(text)
	}
}

func TestWithheld(t *testing.T) {
	wlan := func(n int, name string, passphrase any) Object {
		return object("unifi_wlan", id(n), name, m{"passphrase": passphrase})
	}
	objects := []Object{
		wlan(1, "null", nil),
		wlan(2, "empty", ""),
		wlan(3, "withheld", value.Unknown()),
		wlan(4, "returned", value.Secret(val("hunter22"))),
		object("unifi_radius_profile", id(5), "r", m{
			"key": "k", "token": nil, // optional and computed; password is absent
			"auth_server": l{m{"ip": "a", "secret": "s"}, m{"ip": "b", "secret": nil}},
			"by_name":     m{"office": m{"psk": nil}},
			"rule":        l{m{"port": 1, "secret": "s"}, m{"port": 2}},
		}),
		object("unifi_network", id(6), "n", m{"shape": m{"a": nil, "b": 1}}),
		object("unifi_wlan", id(7), "refused", m{"name": nil}),
	}
	in := Input{Objects: objects, Secrets: map[string]map[string]bool{"unifi_network": {"shape.a": true}}}
	got, _ := render(t, in)
	var listed []string
	for _, w := range got.Withheld {
		if !strings.HasPrefix(w.Address, w.Type+".") {
			t.Fatalf("type of %v", w)
		}
		listed = append(listed, w.Address+" "+w.Path)
	}
	// auth_server[1].secret is required, so a variable; keys is not a string.
	want := []string{
		"unifi_network.n shape.a",
		"unifi_radius_profile.r by_name[office].psk",
		"unifi_radius_profile.r password",
		"unifi_radius_profile.r rule[1].secret",
		"unifi_radius_profile.r token",
		"unifi_wlan.empty passphrase",
		"unifi_wlan.null passphrase",
		"unifi_wlan.withheld passphrase",
	}
	if !slices.Equal(listed, want) {
		t.Fatalf("withheld %q", listed)
	}
	if !slices.ContainsFunc(got.Variables, func(v Variable) bool { return v.Path == "auth_server[1].secret" }) {
		t.Fatalf("variables %v", got.Variables)
	}
	slices.Reverse(in.Objects)
	if again, _ := render(t, in); !slices.Equal(got.Withheld, again.Withheld) {
		t.Fatal("input order changed the list")
	}
}

func TestRefused(t *testing.T) {
	zone := func(n int, read m) Object { return object("unifi_firewall_zone", id(n), "z", read) }
	got, _ := render(t, Input{Objects: []Object{
		zone(1, m{"name": value.Unknown()}),
		zone(2, m{"name": nil}),
		zone(3, m{"network_ids": value.Unknown()}),
		zone(4, m{"network_ids": l{value.Unknown()}}),
		zone(5, m{"network_ids": value.Secret(val(l{"CANARY"}))}),
		{Type: "unifi_nope", ImportID: "6", Read: val(m{})},
		{Type: "unifi_wlan", ImportID: "7", Read: value.Null()},
		zone(8, m{}),
		zone(8, m{}),
		object("unifi_network", id(9), "n", m{"firewall_zone_id": id(1)}),
	}})
	var why []string
	for _, r := range got.Refused {
		why = append(why, r.Why)
	}
	want := []string{
		"name is not known", "name is required and the provider read no value", "network_ids is not known",
		"network_ids[0] is not known", "network_ids is a secret that a variable cannot hold", "it was given twice",
		"the provider has no such resource type", "the provider read nothing",
	}
	if !slices.Equal(why, want) {
		t.Fatalf("refused %q", why)
	}
	// Nothing refers to an object that was not written.
	if len(got.Added) != 2 || !strings.Contains(string(got.Files[0].Blocks), `= "`+id(1)+`"`) {
		t.Fatalf("added %v\n%s", got.Added, got.Files[0].Blocks)
	}
}

func TestLabels(t *testing.T) {
	mod := load(t, map[string]string{
		"a.tf": `resource "unifi_firewall_zone" "a" {
  name = "a"
}
import {
  to = unifi_firewall_zone.b
  id = "x"
}
moved {
  from = unifi_firewall_zone.c
  to   = unifi_firewall_zone.d
}
removed {
  from = unifi_firewall_zone.e
}
`,
		"b.tf":                "resource \"unifi_network\" \"one\" {\n}\n",
		"c.tf":                "resource \"unifi_network\" \"two\" {\n}\n",
		"reconciled_new.tofu": "",
	})
	in := Input{Module: mod, Known: []Known{{"unifi_firewall_zone.f[0]", id(50)}}}
	for i, name := range []string{"A", "b", "c", "d", "e", "f", "a!", "a 2", "  ", "日本", "9 Lives", "Büro"} {
		in.Objects = append(in.Objects, object("unifi_firewall_zone", id(i), name, m{}))
	}
	in.Objects = append(in.Objects, object("unifi_network", id(60), "n", m{}))
	got, files := render(t, in)
	var labels []string
	for _, a := range got.Added {
		labels = append(labels, strings.TrimPrefix(a.Address, "unifi_"))
	}
	want := []string{
		"firewall_zone.a_2", "firewall_zone.a_3", "firewall_zone.a_2_2", "firewall_zone.b_2", "firewall_zone.b_ro",
		"firewall_zone.c_2", "firewall_zone.d_2", "firewall_zone.e_2", "firewall_zone.f_2", "firewall_zone.n_9_lives",
		"firewall_zone.unnamed", "firewall_zone.unnamed_2", "network.n",
	}
	if !slices.Equal(slices.Sorted(slices.Values(labels)), slices.Sorted(slices.Values(want))) {
		t.Fatalf("labels %q", labels)
	}
	// The zones go beside the one file with a zone; networks are in two files.
	if names := slices.Sorted(maps.Keys(files)); !slices.Equal(names, []string{"a.tf", "reconciled_new.tofu"}) {
		t.Fatalf("files %v", names)
	}
}

func TestReferences(t *testing.T) {
	mod := load(t, map[string]string{
		"a.tf": `resource "unifi_network" "a" {
}
resource "unifi_network" "b" {
  for_each = toset(["k"])
}
data "unifi_network" "d" {
}
data "unifi_network" "same" {
}
`,
	})
	known := []Known{
		{"unifi_network.a", id(1)},
		{`unifi_network.b["k"]`, id(2)},
		{"unifi_network.a", id(3)},
		{`unifi_network.b["k"]`, id(3)}, // two claim it
		{"unifi_network.gone", id(4)},
		{"data.unifi_network.undeclared", id(5)},
		{"data.unifi_network.d", id(1)}, // a resource comes first
		{"module.m.unifi_network.x", id(6)},
		{"unifi_network.a", "default"},
	}
	ids := l{id(1), id(2), id(3), id(4), id(5), id(6), "default", "aa:bb:cc:dd:ee:ff", id(7)}
	in := Input{Module: mod, Objects: []Object{object("unifi_firewall_zone", id(7), "z", m{"network_ids": ids})}, Known: known}
	// The evaluation context cannot hold instance keys, so no round trip here.
	in.Schema = schema
	got := Render(in)
	want := `network_ids = [unifi_network.a.id, unifi_network.b["k"].id, "` + id(3) + `", "` + id(4) + `", "` + id(5) +
		`", "` + id(6) + `", "default", "aa:bb:cc:dd:ee:ff", "` + id(7) + `"]`
	if text := string(got.Files[0].Blocks); !strings.Contains(text, want) {
		t.Fatalf("got\n%s", text)
	}
}

func TestCycles(t *testing.T) {
	// a requires nothing: the backlink is cut first, then by strength and name.
	cases := []struct {
		name    string
		objects []Object
		want    []string // references in the code
	}{
		{"backlink", []Object{
			object("unifi_network", id(1), "n", m{"firewall_zone_id": id(2)}),
			object("unifi_firewall_zone", id(2), "z", m{"network_ids": l{id(1)}}),
		}, []string{"unifi_network.n.id"}},
		{"optional over optional computed", []Object{
			object("unifi_network", id(1), "a", m{"parent_id": id(2)}),
			object("unifi_network", id(2), "b", m{"subnet": id(1)}),
		}, []string{"unifi_network.b.id"}},
		{"tie", []Object{
			object("unifi_network", id(1), "a", m{"parent_id": id(2)}),
			object("unifi_network", id(2), "b", m{"parent_id": id(3)}),
			object("unifi_network", id(3), "c", m{"parent_id": id(1)}),
		}, []string{"unifi_network.b.id", "unifi_network.c.id"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, files := render(t, Input{Objects: c.objects})
			var refs []string
			for _, b := range blocks(t, []byte(files["reconciled_new.tf"])) {
				if b.Type != "resource" {
					continue
				}
				for _, a := range b.Body.Attributes {
					for _, v := range a.Expr.Variables() {
						if step, ok := v[1].(hcl.TraverseAttr); ok {
							refs = append(refs, v.RootName()+"."+step.Name+".id")
						}
					}
				}
			}
			slices.Sort(refs)
			if !slices.Equal(refs, c.want) || len(got.Added) != len(c.objects) {
				t.Fatalf("references %q\n%s", refs, files["reconciled_new.tf"])
			}
			reversed := slices.Clone(c.objects)
			slices.Reverse(reversed)
			again, _ := render(t, Input{Objects: reversed})
			if !reflect.DeepEqual(got.Files, again.Files) {
				t.Fatal("input order changed the output")
			}
		})
	}
}

func TestOrder(t *testing.T) {
	objects := []Object{
		object("unifi_network", id(1), "same", m{"parent_id": id(2)}),
		object("unifi_network", id(2), "same", m{}),
		object("unifi_network", id(3), "Same", m{}),
		object("unifi_wlan", id(4), "w", m{"passphrase": value.Secret(val("x"))}),
		object("unifi_wlan", id(5), "w", m{"passphrase": value.Secret(val("y"))}),
		object("unifi_firewall_zone", id(6), "z", m{"name": value.Unknown()}),
	}
	first, _ := render(t, Input{Objects: objects})
	for range 20 {
		objects = append(objects[1:], objects[0])
		objects[0], objects[2] = objects[2], objects[0]
		again, _ := render(t, Input{Objects: objects})
		if !reflect.DeepEqual(first.Files, again.Files) || !slices.Equal(first.Variables, again.Variables) {
			t.Fatal("input order changed the output")
		}
	}
}

func FuzzStrings(f *testing.F) {
	for _, s := range []string{
		"plain", `"}` + "\nresource", "${var.x}", "%{ if true }", "$${a}", "$$${a}", "%%%{", "\\", "\\${", "a\r\n\t\x00", "Büro 日本 🎉",
		"é", "A\u0300", "for", "null", "<<EOT\nx\nEOT", "  ", "a.b", "$", "{", "\u2028\ufeff\U000e0001",
	} {
		f.Add(s, s)
	}
	f.Fuzz(func(t *testing.T, a, b string) {
		if !utf8.ValidString(a) || !utf8.ValidString(b) {
			t.Skip("JSON has no invalid UTF-8")
		}
		// A plan's strings, map keys included, have been through cty, which composes them.
		a, b = cty.NormalizeString(a), cty.NormalizeString(b)
		read := m{"key": a, "auth_server": l{m{"ip": b, "secret": "s"}}, "by_name": m{a: m{}, b: m{}}, "labels": m{a: m{"v": b}}}
		got, files := render(t, Input{Objects: []Object{
			object("unifi_radius_profile", id(1), a, read),
			{Type: "unifi_network", ImportID: b, Name: b, Read: val(m{"name": a, "tags": m{a: b, b: a}, "shape": m{"a": b}})},
		}})
		if len(got.Refused) != 0 {
			t.Fatal(got.Refused)
		}
		// Nothing a string holds can add a block, and import ids stay as given.
		var imported []string
		for _, text := range files {
			for _, block := range blocks(t, []byte(text)) {
				if !slices.Contains([]string{"import", "resource", "variable"}, block.Type) {
					t.Fatalf("block %s\n%s", block.Type, text)
				}
				if block.Type == "import" {
					v, diags := block.Body.Attributes["id"].Expr.Value(nil)
					if diags.HasErrors() {
						t.Fatal(diags)
					}
					imported = append(imported, v.AsString())
				}
			}
		}
		var want []string
		for _, a := range got.Added {
			want = append(want, cty.StringVal(a.ImportID).AsString())
		}
		slices.Sort(imported)
		slices.Sort(want)
		if !slices.Equal(imported, want) {
			t.Fatalf("imported %q, want %q", imported, want)
		}
	})
}
