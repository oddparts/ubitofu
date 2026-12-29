// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package policy

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

// testdata/surface.json is the provider's surface.Resources at commit
// 56891909, cut to top-level attribute paths and element keys.
func TestAgainstProviderSurface(t *testing.T) {
	src, err := os.ReadFile("testdata/surface.json")
	if err != nil {
		t.Fatal(err)
	}
	var resources []struct {
		Type        string              `json:"type"`
		Endpoint    string              `json:"endpoint"`
		Match       map[string][]string `json:"match"`
		ImportID    string              `json:"import_id"`
		Attributes  []string            `json:"attributes"`
		ElementKeys map[string]string   `json:"element_keys"`
	}
	if err := json.Unmarshal(src, &resources); err != nil {
		t.Fatal(err)
	}
	// surface matches on purpose alone, which also takes VPN types the provider
	// does not model.
	differs := map[string]map[string][]string{
		"unifi_site_to_site_vpn": {"purpose": {"site-vpn"}, "vpn_type": {"ipsec-vpn"}},
	}
	var types []string
	for _, r := range resources {
		types = append(types, r.Type)
		p, ok := For(r.Type)
		if !ok {
			t.Errorf("%s: no policy", r.Type)
			continue
		}
		match := r.Match
		if m, ok := differs[r.Type]; ok {
			if maps.EqualFunc(match, m, slices.Equal) {
				t.Errorf("%s: surface no longer differs", r.Type)
			}
			match = m
		}
		if p.Endpoint != r.Endpoint || p.ImportID != r.ImportID || !maps.EqualFunc(p.Match, match, slices.Equal) {
			t.Errorf("%s: got %s %s %v, surface has %s %s %v",
				r.Type, p.Endpoint, p.ImportID, p.Match, r.Endpoint, r.ImportID, match)
		}
		for _, attr := range slices.Concat(p.Key, p.Backlinks, slices.Collect(maps.Keys(p.ElementKeys))) {
			if !slices.Contains(r.Attributes, attr) {
				t.Errorf("%s: no attribute %s", r.Type, attr)
			}
		}
		if len(p.ElementKeys)+len(r.ElementKeys) > 0 && !maps.Equal(p.ElementKeys, r.ElementKeys) {
			t.Errorf("%s: element keys %v, surface has %v", r.Type, p.ElementKeys, r.ElementKeys)
		}
	}
	slices.Sort(types)
	if !slices.Equal(types, Types()) {
		t.Errorf("types with a policy %v, in surface %v", Types(), types)
	}
}

// What an upgrade makes of a gateway's own echo server and DNS checks.
const migratedSLA = `{"_id":"s1","name":"Custom Verification","monitor_health_type":"MAJORITY","monitors":[
	{"monitor_id":1,"type":"ICMP","target":"192.0.2.1","interval":3,"time_period":60,
	 "alert":{"threshold_policy":"any","loss_threshold":50}},
	{"monitor_id":2,"type":"DNS","target":"1.1.1.1","domain":"ui.com","interval":10,"time_period":30,
	 "alert":{"threshold_policy":"any","latency_threshold":1500,"loss_threshold":100}},
	{"monitor_id":3,"type":"DNS","target":"8.8.8.8","domain":"ui.com","interval":10,"time_period":30,
	 "alert":{"threshold_policy":"any","latency_threshold":1500,"loss_threshold":100}}]}`

func TestAdoptable(t *testing.T) {
	for _, tc := range []struct {
		typ, record string
		want        bool
	}{
		{"unifi_wlan", `{}`, true},
		{"unifi_radius_profile", `{"attr_no_delete":true}`, false},
		{"unifi_ap_group", `{"attr_hidden_id":"default"}`, false},
		// The primary LAN and WAN are built in, and still taken into code.
		{"unifi_network", `{"attr_no_delete":true,"attr_hidden_id":"LAN"}`, true},
		{"unifi_wan", `{"attr_no_delete":true,"attr_hidden_id":"WAN"}`, true},
		{"unifi_site", `{"attr_no_delete":true,"attr_hidden_id":"default"}`, true},
		{"unifi_client", `{"fixed_ip":"192.0.2.10"}`, true},
		{"unifi_client", `{"fixed_ip":""}`, false},
		{"unifi_client", `{}`, false},
		{"unifi_device", `{"adopted":true}`, true},
		{"unifi_device", `{"adopted":false}`, false},
		{"unifi_firewall_policy", `{"predefined":false,"source":{"matching_target":"ANY"}}`, true},
		{"unifi_firewall_policy", `{"predefined":true}`, false},
		{"unifi_firewall_policy", `{"predefined":false,"destination":{"matching_target":"app"}}`, false},
		{"unifi_firewall_zone", `{"default_zone":false}`, true},
		{"unifi_firewall_zone", `{"default_zone":true}`, false},
		{"unifi_firewall_policy_order", `{"predefined":false}`, false},
		{"unifi_acl_rule", `{"predefined":false}`, true},
		{"unifi_acl_rule", `{"predefined":true,"origin_type":"object_acl_rule"}`, false},
		{"unifi_qos_rule", `{}`, true},
		{"unifi_qos_rule", `{"predefined":true}`, false},
		{"unifi_wan_sla", `{"name":"Fiber","monitor_health_type":"ALL","monitors":[]}`, true},
		{"unifi_wan_sla", migratedSLA, false},
		{"unifi_wan_sla", strings.Replace(migratedSLA, `"loss_threshold":50`, `"loss_threshold":20`, 1), true},
		{"unifi_schedule_task", `{"action":"upgrade"}`, true},
		{"unifi_schedule_task", `{"action":"other"}`, false},
		{"unifi_account", `{}`, false},
		{"unifi_power_supervisor", `{}`, false},
		{"unifi_global_config_network", `{}`, false},
	} {
		var record map[string]any
		if err := json.Unmarshal([]byte(tc.record), &record); err != nil {
			t.Fatal(err)
		}
		p, ok := For(tc.typ)
		if !ok {
			t.Fatalf("%s: no policy", tc.typ)
		}
		if got := p.Adoptable(record); got != tc.want {
			t.Errorf("%s %s: adoptable %v, want %v", tc.typ, tc.record, got, tc.want)
		}
	}
}
