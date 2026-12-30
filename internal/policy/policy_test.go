// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package policy

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"oddparts.dev/terraform-provider-unifi/surface"
)

// A resource the provider gains needs a decision here, and what the table names
// has to exist.
func TestAgainstProviderSurface(t *testing.T) {
	var types []string
	for _, r := range surface.Resources {
		types = append(types, r.Type)
		p, _ := For(r.Type)
		for _, attr := range slices.Concat(p.Key, p.Backlinks) {
			if !slices.ContainsFunc(r.Attributes, func(a surface.Attribute) bool { return a.Path == attr }) {
				t.Errorf("%s: no attribute %s", r.Type, attr)
			}
		}
	}
	slices.Sort(types)
	if !slices.Equal(types, Types()) {
		t.Errorf("types with a policy %v, in the provider %v", Types(), types)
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
		{"unifi_wan_sla", strings.Replace(migratedSLA, "192.0.2.1", "ping.example.test", 1), false},
		{"unifi_wan_sla", strings.Replace(migratedSLA, `"loss_threshold":50`, `"loss_threshold":20`, 1), true},
		{"unifi_wan_sla", strings.Replace(migratedSLA, "1.1.1.1", "9.9.9.9", 1), true},
		{"unifi_wan_sla", strings.Replace(migratedSLA, "ui.com", "example.test", 1), true},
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
