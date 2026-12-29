// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const moved = "live_order_change"

func addresses(items []Item) []string {
	var out []string
	for _, i := range items {
		out = append(out, i.Address)
	}
	return out
}

// A policy moved in the UI is reported, and written once the code sets the order.
func TestPolicyOrder(t *testing.T) {
	c := controllers.Controller(t)
	ui := newUI(t, c)
	on := site{t, ui}
	var ids []string
	for i := range 3 {
		ids = append(ids, idOf(policies.add(on, fmt.Sprintf("order-%d", i), i+1)))
	}
	from, to := on.zone("internal"), on.zone("external")
	reorder := func(t *testing.T, before, after []string) {
		t.Helper()
		ui.call(t, http.MethodPut, "v2/firewall-policies/batch-reorder", object{
			"source_zone_id": from, "destination_zone_id": to, "before_predefined_ids": before, "after_predefined_ids": after,
		})
	}
	s := newSandbox(t, c)
	_, noise := s.Adopt("reconcile")
	var at []string
	for _, id := range ids {
		at = append(at, s.Address(policies.typ, id))
	}

	step(t, s, "not in the code", func(t *testing.T) {
		if got := s.Take("reconcile").reason(moved); len(got) > 0 {
			t.Errorf("moves reported before there were any: %v", addresses(got))
		}
		before := s.Files()
		reorder(t, []string{ids[2], ids[0], ids[1]}, []string{})
		if got := addresses(s.Take("reconcile").reason(moved)); !slices.Equal(got, at[2:]) {
			t.Errorf("reported as moved: %v, want %s", got, at[2])
		}
		s.Unchanged(before)
		reorder(t, []string{ids[2], ids[0]}, []string{ids[1]})
		if got := addresses(s.Take("reconcile").reason(moved)); len(got) != 2 || !slices.Contains(got, at[1]) || !slices.Contains(got, at[2]) {
			t.Errorf("reported as moved: %v, want %s and %s", got, at[1], at[2])
		}
		s.Unchanged(before)
		s.Clean("after moves the code cannot say", noise)
	})
	step(t, s, "in the code", func(t *testing.T) {
		s.write("order.tf", fmt.Sprintf(`resource "unifi_firewall_policy_order" "out" {
  source_zone_id      = %q
  destination_zone_id = %q
  before_predefined_ids = [
    %s.id, # first
    %s.id,
  ]
}
`, from, to, at[0], at[1]))
		s.Apply()
		s.Settle()
		if got := s.Take("reconcile").reason(moved); len(got) > 0 {
			t.Errorf("applying the order was taken for moves: %v", addresses(got))
		}

		reorder(t, []string{ids[1], ids[2], ids[0]}, []string{})
		r := s.Take("reconcile")
		if !has(r.reason("live_only_change"), "unifi_firewall_policy_order.out") {
			t.Errorf("the new order was not captured: %s", scrub(string(r.Raw)))
		}
		s.Holds("unifi_firewall_policy_order.out", `(?s)`+at[1]+`\.id,.*`+at[0]+`\.id, # first`)
		s.Clean("after capturing the order", noise)
	})
	step(t, s, "a policy in the list is deleted", func(t *testing.T) {
		before := s.Files()
		policies.delete(site{t, ui}, object{"_id": ids[1]})
		r := s.Run("reconcile")
		if r.Code != 3 || !slices.ContainsFunc(r.Outcome.Items, func(i Item) bool { return i.Address == at[1] }) {
			t.Errorf("exit %d does not say that the order still names %s: %s", r.Code, at[1], scrub(string(r.Raw)))
		}
		s.Unchanged(before)
	})
}

func TestQoSOrder(t *testing.T) {
	c := controllers.Controller(t)
	ui := newUI(t, c)
	var ids []string
	for i := range 3 {
		ids = append(ids, idOf(qosRules.add(site{t, ui}, fmt.Sprintf("order-%d", i), i+1)))
	}
	s := newSandbox(t, c)
	s.Adopt("reconcile")
	s.Settle()
	before := s.Files()
	ui.call(t, http.MethodPut, "v2/qos-rules/batch-reorder", []string{ids[2], ids[0], ids[1]})
	want := []string{s.Address(qosRules.typ, ids[2])}
	if got := addresses(s.Take("reconcile").reason(moved)); !slices.Equal(got, want) {
		t.Errorf("reported as moved: %v, want %v", got, want)
	}
	s.Unchanged(before)
}

// What a policy can match by, taken into code and then changed in the UI.
func TestPolicyMatches(t *testing.T) {
	c := controllers.Controller(t)
	ui := newUI(t, c)
	on := site{t, ui}
	domains := func(name string) string {
		return idOf(ui.create(t, firewallGroups.collection, object{
			"name": name, "group_type": "domain-group", "group_members": []string{name + ".example.com"},
		}))
	}
	one, two := domains("one"), domains("two")
	source, destination := end(on.zone("internal")), end(on.zone("external"))
	with := func(side, match object) object {
		out := maps.Clone(side)
		maps.Copy(out, match)
		return out
	}
	mac := func(macs ...string) object {
		return object{"source": with(source, object{"matching_target": "MAC", "matching_target_type": "SPECIFIC", "macs": macs})}
	}
	region := func(regions ...string) object {
		return object{"destination": with(destination, object{
			"matching_target": "REGION", "matching_target_type": "SPECIFIC", "regions": regions,
		})}
	}
	web := func(group string) object {
		return object{"destination": with(destination, object{
			"matching_target": "WEB", "matching_target_type": "OBJECT", "web_matching_type": "CUSTOM", "web_group_id": group,
		})}
	}
	cases := []struct {
		name          string
		was, now      object
		first, second string
	}{
		{"mac", mac("00:00:5e:00:53:01"), mac("00:00:5e:00:53:01", "00:00:5e:00:53:02"), `macs\s*=\s*\["00:00:5e:00:53:01"\]`, `"00:00:5e:00:53:02"`},
		{"region", region("NZ"), region("NZ", "US"), `regions\s*=\s*\["NZ"\]`, `"US"`},
		{"web", web(one), web(two), `web_group_id\s*=\s*unifi_firewall_group\.one\.id`, `web_group_id\s*=\s*(unifi_firewall_group\.two\.id|"` + two + `")`},
		{"any to mac", nil, mac("00:00:5e:00:53:03"), `matching_target\s*=\s*"ANY"`, `"00:00:5e:00:53:03"`},
	}
	ids := map[string]string{}
	for i, tc := range cases {
		o := policies.create(on, "match-"+strings.ReplaceAll(tc.name, " ", "-"), i+1)
		maps.Copy(o, tc.was)
		ids[tc.name] = idOf(ui.create(t, policies.collection, o))
	}
	s := newSandbox(t, c)
	_, noise := s.Adopt("reconcile")
	for _, tc := range cases {
		s.Holds(s.Address(policies.typ, ids[tc.name]), tc.first)
		ui.edit(t, policies.collection, ids[tc.name], tc.now)
	}
	s.Take("reconcile")
	for _, tc := range cases {
		s.Holds(s.Address(policies.typ, ids[tc.name]), tc.second)
	}
	s.Clean("after capturing the matches", noise)
}

// A WAN names its SLA profile, and follows the UI to another.
func TestWANNamesItsSLA(t *testing.T) {
	c := controllers.Controller(t)
	ui := newUI(t, c)
	on := site{t, ui}
	one, two := wanSLAs.add(on, "one", 1), wanSLAs.add(on, "two", 2)
	wan := idOf(ui.create(t, networks.collection, object{
		"name": "uplink", "purpose": "wan", "wan_networkgroup": "WAN", "wan_type": "dhcp", "wan_sla": idOf(one),
		"wan_load_balance_type": "failover-only", // Network 11 requires one
	}))
	s := newSandbox(t, c)
	_, noise := s.Adopt("reconcile")
	at := s.Address("unifi_wan", wan)
	s.Holds(at, `(?m)^\s*sla_profile_id\s*=\s*unifi_wan_sla\.one\.id$`)
	ui.edit(t, networks.collection, wan, object{"wan_sla": idOf(two)})
	r := s.Take("reconcile")
	if !has(r.reason("live_only_change"), at) {
		t.Errorf("the other profile was not captured: %s", scrub(string(r.Raw)))
	}
	s.Holds(at, `(?m)^\s*sla_profile_id\s*=\s*unifi_wan_sla\.two\.id$`)
	s.Clean("after capturing the WAN's profile", noise)
}
