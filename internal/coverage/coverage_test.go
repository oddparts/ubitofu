// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package coverage

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"oddparts.dev/ubitofu/internal/controller"
)

var wire = Wire{
	"unifi_wlan": {"_id", "name", "schedule", "schedule.start", "meta_tags"},
	"unifi_setting": {
		"mgmt.led_enabled", "dpi.fingerprintingEnabled", "doh.servers", "doh.servers.enabled",
	},
	"unifi_firewall_policy": {"name"},
	"unifi_device":          {"name"},
	"unifi_ap_group":        {"name"},
	"unifi_future":          {"name"},
}

func record(typ, raw string) controller.Record {
	return controller.Record{Type: typ, Endpoint: "rest/x", Raw: json.RawMessage(raw)}
}

func records(raw ...string) controller.Collection {
	var c controller.Collection
	for _, r := range raw {
		c.Records = append(c.Records, json.RawMessage(r))
	}
	return c
}

// allRead is every coverage endpoint listed and empty.
func allRead() map[string]controller.Collection {
	extra := map[string]controller.Collection{}
	for _, e := range Endpoints() {
		extra[e] = controller.Collection{}
	}
	return extra
}

func lines(findings []Finding) []string {
	var out []string
	for _, f := range findings {
		out = append(out, f.Kind+" "+f.Name+": "+f.Detail)
	}
	return out
}

func check(t *testing.T, list string, got []Finding, want ...string) {
	t.Helper()
	if !slices.Equal(lines(got), want) {
		t.Errorf("%s:\n got %q\nwant %q", list, lines(got), want)
	}
}

func TestBuckets(t *testing.T) {
	inv := controller.Inventory{
		NotServed: []string{"unifi_dpi_app"},
		Records: []controller.Record{
			record("unifi_wlan", `{"_id":"a","name":"n","site_id":"s","attr_no_edit":true,"new_flag":true,
				"x_iapp_key":"k","x_has_key":false,"schedule":[{"start":"1","stop":"2"}],"meta_tags":{"anything":1}}`),
			record("unifi_wlan", `{"name":"m","schedule":{"stop":"2"},"psk":"p"}`),
			record("unifi_setting", `[
				{"key":"mgmt","_id":"1","led_enabled":true,"x_mgmt_key":"k"},
				{"key":"dpi","fingerprintingEnabled":true},
				{"key":"doh","servers":[{"enabled":true,"stamp":"s"}]},
				{"key":"peer_to_peer","psk":"p","enabled":true,"x_on":true},
				{"key":"mdns","mode":"all"},
				{"key":"empty","_id":"2","site_id":"s"},
				{"key":"super_mgmt","x_secret":"s"}]`),
			record("", `{"purpose":"something-else"}`),
			record("", `{"attr_no_delete":true}`),
			record("unifi_power_supervisor", `{"name":"n"}`),
			record("unifi_device", `{"name":"n","adopted":true,"uptime":1}`),
			record("unifi_nat", `{"description":"d"}`),
			record("unifi_ap_group", `{"name":"n","attr_hidden_id":"x","unseen":1}`),
			record("unifi_firewall_policy", `{"name":"n","predefined":false,"source":{"matching_target":"APP"},"z":1}`),
			record("unifi_firewall_policy", `{"name":"n","predefined":true,"y":1}`),
			record("unifi_wan_sla", `{"name":"Custom Verification","monitor_health_type":"MAJORITY","monitors":[
				{"type":"ICMP","target":"192.0.2.1","interval":3,"time_period":60,"alert":{"threshold_policy":"any","loss_threshold":50}},
				{"type":"DNS","target":"1.1.1.1","domain":"ui.com","interval":10,"time_period":30,
				 "alert":{"threshold_policy":"any","latency_threshold":1500,"loss_threshold":100}},
				{"type":"DNS","target":"8.8.8.8","domain":"ui.com","interval":10,"time_period":30,
				 "alert":{"threshold_policy":"any","latency_threshold":1500,"loss_threshold":100}}]}`),
		},
	}
	extra := allRead()
	delete(extra, "rest/channelplan")
	extra["v2/api/site/{site}/device-tags"] = controller.Collection{Err: errors.New("503")}
	extra["rest/hotspot2conf"] = controller.Collection{NotServed: true}
	extra["v2/api/site/{site}/trafficrules"] = records(`{"name":"q"}`, `{"name":"d","attr_hidden_id":"d"}`)

	inv.Extra = extra
	r := New(inv, wire, nil)
	check(t, "gaps", r.Gaps,
		"endpoint rest/x: holds objects no resource type models",
		"endpoint v2/api/site/{site}/trafficrules: traffic rules have no provider resource",
		"field unifi_setting doh.servers[].stamp: the provider does not map it",
		"field unifi_setting mgmt.x_mgmt_key: the provider does not map it (looks like a secret)",
		"field unifi_setting peer_to_peer.psk: the provider does not map it (looks like a secret)",
		"field unifi_wlan new_flag: the provider does not map it",
		"field unifi_wlan psk: the provider does not map it (looks like a secret)",
		"field unifi_wlan schedule.stop: the provider does not map it",
		"field unifi_wlan schedule[].stop: the provider does not map it",
		"field unifi_wlan x_has_key: the provider does not map it",
		"field unifi_wlan x_iapp_key: the provider does not map it (looks like a secret)",
		"resource unifi_firewall_policy: the provider cannot express a policy that matches an application",
		"resource unifi_future: the provider has it; ubitofu does not",
		"section mdns: the provider's unifi_setting lacks it",
		"section peer_to_peer: the provider's unifi_setting lacks it",
	)
	check(t, "not checked", r.NotChecked,
		"endpoint rest/channelplan: channel plans were not read",
		"endpoint v2/api/site/{site}/device-tags: device tags were not read",
		"field unifi_device: rest/x mixes settings with live statistics",
		"field unifi_nat: no map of the provider's fields",
		"field unifi_power_supervisor: no map of the provider's fields",
	)
	check(t, "not served", r.NotServed,
		"endpoint rest/hotspot2conf: the controller does not serve it",
		"resource unifi_dpi_app: the controller does not serve it",
	)
	check(t, "accepted", r.Accepted,
		"endpoint rest/x: built-in objects cannot be managed",
		"endpoint v2/api/site/{site}/trafficrules: built-in traffic rules cannot be managed",
		"resource unifi_power_supervisor: ubitofu never adopts it",
		"resource unifi_wan_sla: a profile is as a gateway upgrade makes it, apart perhaps from its ping target",
		"section super_mgmt: console-scope; a site-scoped unifi_setting cannot model it",
	)
}

func TestNothingReadIsNotChecked(t *testing.T) {
	r := New(controller.Inventory{Records: []controller.Record{
		record("unifi_setting", `[{"key":"mdns","mode":"all"}]`),
	}}, nil, nil)
	if len(r.NotChecked) != len(Endpoints())+1 || len(r.Gaps) != 0 {
		t.Errorf("gaps %q, not checked %q", lines(r.Gaps), lines(r.NotChecked))
	}
}

func TestNoUserData(t *testing.T) {
	const c = "canary" // in every place a record can hold the user's data
	inv := controller.Inventory{Records: []controller.Record{
		{Type: "unifi_wlan", Endpoint: "rest/wlanconf", ImportID: c, Name: c, Raw: json.RawMessage(`{
			"_id":"canary","name":"canary","site_id":"canary","extra":"canary",
			"nested":{"canary":{"canary":"canary"}},"list":["canary",{"canary":"canary"}],
			"x_password":"canary","meta_tags":{"canary":"canary"},
			"schedule":[{"start":"canary","aa:bb:canary":1,"canary.lan":1,"64b0c0ffee0ddba11ca9a9a9":"canary"}],
			"canary host":1,"10.0.0.canary":1}`)},
		record("unifi_setting", `[{"key":"canary-1","x_password":"canary"},{"key":"mgmt","led_enabled":"canary"},
			{"key":"doh","servers":[{"enabled":"canary"},"canary"]}]`),
		record("", `{"name":"canary","purpose":"canary"}`),
	}}
	inv.Extra = map[string]controller.Collection{
		"rest/channelplan":  records(`{"name":"canary","canary":"canary"}`, `"canary"`),
		"rest/hotspot2conf": {Err: errors.New(c)},
	}
	md := string(New(inv, wire, nil).Markdown())
	for _, leak := range []string{c, "64b0c0ffee", "aa:bb", "10.0.0"} {
		if strings.Contains(md, leak) {
			t.Errorf("%q is in the report:\n%s", leak, md)
		}
	}
	if !strings.Contains(md, "field unifi_wlan schedule[].(not a field name): ") {
		t.Errorf("the unprintable keys are not reported:\n%s", md)
	}
}

func TestMarkdown(t *testing.T) {
	const want = `# Provider coverage

Generated by ` + "`ubitofu`" + ` — do not edit; every run rewrites this file.
A new gap line appears when coverage changes; review and commit it once accepted.
Gaps close via provider PRs (settable attributes for real config,
computed + sensitive for controller internals), never via ignore lists.

## Gaps

- field unifi_wlan a: the provider does not map it
- field unifi_wlan b: the provider does not map it

## Not checked

None.

## Not served

None.

## Accepted

None.
`
	// Neither record order nor the number of objects changes the file.
	first, second := record("unifi_wlan", `{"b":1}`), record("unifi_wlan", `{"a":1}`)
	for _, order := range [][]controller.Record{{first, second}, {second, first, second}} {
		inv := controller.Inventory{Records: order, Extra: allRead()}
		got := string(New(inv, Wire{"unifi_wlan": {"name"}}, nil).Markdown())
		if got != want {
			t.Errorf("got:\n%s", got)
		}
	}
}

// A field the provider only reads is not managed, and says so.
func TestReadOnly(t *testing.T) {
	inv := controller.Inventory{
		Records: []controller.Record{record("unifi_wlan",
			`{"name":"n","hits":1,"cloud":{"a":1,"b":2},"peer":{"ip":"i","iid":"x"}}`)},
		Extra: allRead(),
	}
	got := New(inv, Wire{"unifi_wlan": {"name", "peer.ip"}},
		Wire{"unifi_wlan": {"name", "hits", "cloud", "cloud.a", "cloud.b", "peer.iid"}})
	const reads = ": the provider reads it but cannot set it"
	check(t, "accepted", got.Accepted,
		"field unifi_wlan cloud"+reads, "field unifi_wlan hits"+reads, "field unifi_wlan peer.iid"+reads)
	check(t, "gaps", got.Gaps)
}
