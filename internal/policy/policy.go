// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package policy holds what ubitofu decides per resource type: which controller
// records are the type's, which may be taken into code and what names them.
package policy

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Adoption says who may write an unmanaged object into code.
type Adoption int

// The values of Policy.Adoption.
const (
	ByReconcile Adoption = iota
	ByGenerate           // generate only, never reconcile
	Never
)

// Deletion says what to do with a managed object deleted in the UI.
type Deletion int

// The values of Policy.Deletion.
const (
	Remove Deletion = iota
	Ask
)

// Policy is the rules for one resource type.
type Policy struct {
	Type string
	// Endpoint is the records' collection, possibly with {site} and {network_id}.
	Endpoint string
	// Match names, per record key, the values that make a record in a shared
	// collection this type's.
	Match map[string][]string
	// ImportID is "{id}", "{mac}", "{site}", "{network_id}:{id}" or
	// "{source_zone_id}:{destination_zone_id}".
	ImportID string

	Adoption Adoption
	Deletion Deletion
	// NoCreate forbids an apply that would create the object.
	NoCreate bool
	// Key is the attributes that still name an object whose id changed.
	Key []string
	// Backlinks are attributes mirroring another object's list.
	Backlinks []string
	// ElementKeys names, per collection attribute, the member identifying an element.
	ElementKeys map[string]string

	filter func(record map[string]any) bool // nil leaves out built-in objects
}

// Matches reports whether a record of the type's collection is of this type.
func (p Policy) Matches(record map[string]any) bool {
	for key, allowed := range p.Match {
		value, _ := record[key].(string)
		if !slices.Contains(allowed, value) {
			return false
		}
	}
	return true
}

// Adoptable reports whether a matching record is one to take into code, by
// whoever Adoption allows. It says nothing about whether the object exists.
func (p Policy) Adoptable(record map[string]any) bool {
	if p.Adoption == Never {
		return false
	}
	if p.filter != nil {
		return p.filter(record)
	}
	hidden, _ := record["attr_hidden_id"].(string)
	return record["attr_no_delete"] != true && hidden == ""
}

// For returns the rules of a resource type.
func For(typ string) (Policy, bool) {
	p, ok := table[typ]
	if !ok {
		return Policy{}, false
	}
	p.Type = typ
	if p.ImportID == "" {
		p.ImportID = "{id}"
	}
	if p.Key == nil {
		p.Key = []string{"name"}
	}
	return p, true
}

// Types lists every resource type with rules, sorted.
func Types() []string { return slices.Sorted(maps.Keys(table)) }

const (
	networks = "rest/networkconf"
	v2       = "v2/api/site/{site}/"
)

func purpose(values ...string) map[string][]string {
	return map[string][]string{"purpose": values}
}

// every is the filter of types whose Match, if any, already says it all.
func every(map[string]any) bool { return true }

func is(key string, want bool) func(map[string]any) bool {
	return func(r map[string]any) bool { return r[key] == want }
}

// UniFi lists its own tasks, such as backups, but the provider only has upgrades.
func upgradesFirmware(r map[string]any) bool { return r["action"] == "upgrade" }

func hasFixedIP(r map[string]any) bool {
	ip, _ := r["fixed_ip"].(string)
	return ip != ""
}

// The provider cannot express a policy that matches on an application.
func noAppTarget(r map[string]any) bool {
	for _, side := range []string{"source", "destination"} {
		target, _ := r[side].(map[string]any)
		if kind, _ := target["matching_target"].(string); strings.EqualFold(kind, "APP") {
			return false
		}
	}
	return r["predefined"] == false
}

// UniFi derives predefined rules from its objects and lists them with the others.
func notPredefined(r map[string]any) bool { return r["predefined"] != true }

// An upgrade turns a gateway's old echo and DNS checks into a profile. Nothing
// marks it, so it is told by its content until someone edits it.
func notMigrated(r map[string]any) bool {
	monitors, _ := r["monitors"].([]any)
	var checks []string
	for _, m := range monitors {
		m, _ := m.(map[string]any)
		alert, _ := m["alert"].(map[string]any)
		checks = append(checks, fmt.Sprint(m["type"], m["interval"], m["time_period"],
			alert["threshold_policy"], alert["latency_threshold"], alert["loss_threshold"], alert["jitter_threshold"]))
	}
	icmp := fmt.Sprint("ICMP", 3, 60, "any", nil, 50, nil)
	dns := fmt.Sprint("DNS", 10, 30, "any", 1500, 100, nil)
	return r["name"] != "Custom Verification" || r["monitor_health_type"] != "MAJORITY" ||
		!slices.Equal(checks, []string{icmp, dns, dns})
}

var table = map[string]Policy{
	"unifi_account":           {Endpoint: "rest/account", Adoption: Never}, // deprecated alias of radius_user
	"unifi_acl_rule":          {Endpoint: v2 + "acl-rules", filter: notPredefined},
	"unifi_ap_group":          {Endpoint: v2 + "apgroups"},
	"unifi_bgp":               {Endpoint: v2 + "bgp/config", ImportID: "{site}", Deletion: Ask, Key: []string{"site"}},
	"unifi_client":            {Endpoint: "rest/user", ImportID: "{mac}", Key: []string{"mac"}, filter: hasFixedIP},
	"unifi_client_qos_rate":   {Endpoint: "rest/usergroup"},
	"unifi_content_filtering": {Endpoint: v2 + "content-filtering"},
	"unifi_device": {
		Endpoint: "stat/device", ImportID: "{mac}", Key: []string{"mac"}, NoCreate: true, filter: is("adopted", true),
		ElementKeys: map[string]string{"port_override": "index", "radio_table": "name"},
	},
	"unifi_dhcp_option":     {Endpoint: "rest/dhcpoption"},
	"unifi_dns_record":      {Endpoint: v2 + "static-dns", Key: []string{"name", "record_type"}},
	"unifi_dpi_app":         {Endpoint: "rest/dpiapp"},
	"unifi_dpi_group":       {Endpoint: "rest/dpigroup"},
	"unifi_dynamic_dns":     {Endpoint: "rest/dynamicdns", Key: []string{"host_name"}}, //nolint:misspell // the controller's path
	"unifi_firewall_group":  {Endpoint: "rest/firewallgroup"},
	"unifi_firewall_policy": {Endpoint: v2 + "firewall-policies", filter: noAppTarget},
	// An order is not an object, so nothing in UniFi shows that one is missing.
	"unifi_firewall_policy_order": {
		Endpoint: v2 + "firewall-policies", ImportID: "{source_zone_id}:{destination_zone_id}", Adoption: Never,
		Key: []string{"source_zone_id", "destination_zone_id"},
	},
	"unifi_firewall_rule": {Endpoint: "rest/firewallrule"},
	"unifi_firewall_zone": {Endpoint: v2 + "firewall/zone", filter: is("default_zone", false)},
	"unifi_global_config_network": {
		Endpoint: v2 + "global/config/network", ImportID: "{site}", Adoption: Never, Deletion: Ask, Key: []string{"site"},
	},
	"unifi_hotspot_op":      {Endpoint: "rest/hotspotop"},
	"unifi_hotspot_package": {Endpoint: "rest/hotspotpackage"},
	"unifi_nat":             {Endpoint: v2 + "nat", Key: []string{"description"}},
	"unifi_network": {
		Endpoint: networks, Match: purpose("corporate", "guest", "vlan-only"), filter: every,
		Backlinks: []string{"firewall_zone_id"},
	},
	"unifi_ospf_router":      {Endpoint: v2 + "ospf/router", Key: []string{"router_id"}},
	"unifi_port_forward":     {Endpoint: "rest/portforward"},
	"unifi_port_profile":     {Endpoint: "rest/portconf"},
	"unifi_power_supervisor": {Endpoint: v2 + "power-supervisors", Adoption: Never, Key: []string{"device_mac"}},
	"unifi_qos_rule":         {Endpoint: v2 + "qos-rules", filter: notPredefined},
	"unifi_radius_profile":   {Endpoint: "rest/radiusprofile"},
	"unifi_radius_user":      {Endpoint: "rest/account"},
	"unifi_schedule_task":    {Endpoint: "rest/scheduletask", filter: upgradesFirmware},
	"unifi_setting": {
		Endpoint: "get/setting", ImportID: "{site}", Adoption: ByGenerate, Deletion: Ask,
		Key: []string{"site"}, filter: every,
	},
	"unifi_site": {Endpoint: "api/self/sites", Adoption: ByGenerate, Deletion: Ask, filter: every},
	"unifi_site_to_site_vpn": {
		Endpoint: networks, filter: every,
		Match: map[string][]string{"purpose": {"site-vpn"}, "vpn_type": {"ipsec-vpn"}},
	},
	"unifi_static_route":  {Endpoint: "rest/routing"},
	"unifi_traffic_route": {Endpoint: v2 + "trafficroutes", Key: []string{"description"}},
	"unifi_vpn_client": {
		Endpoint: networks, filter: every,
		Match: map[string][]string{"purpose": {"vpn-client"}, "vpn_type": {"wireguard-client"}},
	},
	"unifi_vpn_server": {Endpoint: networks, Match: purpose("remote-user-vpn"), filter: every},
	"unifi_wan":        {Endpoint: networks, Match: purpose("wan"), filter: every},
	"unifi_wan_sla":    {Endpoint: v2 + "wan-slas", filter: notMigrated},
	"unifi_wireguard_peer": {
		Endpoint: v2 + "wireguard/{network_id}/users", ImportID: "{network_id}:{id}", Key: []string{"public_key"},
	},
	"unifi_wlan":       {Endpoint: "rest/wlanconf"},
	"unifi_wlan_group": {Endpoint: "rest/wlangroup"},
}
