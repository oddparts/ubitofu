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
	"sync"

	"oddparts.dev/terraform-provider-unifi/surface"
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
	resource := resources()[typ]
	if !ok || resource.Type == "" {
		return Policy{}, false
	}
	p.Type, p.Endpoint, p.ImportID = typ, resource.Endpoint, resource.ImportID
	if p.Match == nil {
		p.Match = resource.Match
	}
	p.ElementKeys = map[string]string{}
	for _, a := range resource.Attributes {
		if a.ElementKey != "" && !strings.Contains(a.Path, ".") {
			p.ElementKeys[a.Path] = a.ElementKey
		}
	}
	if p.Key == nil {
		p.Key = []string{"name"}
	}
	return p, true
}

var resources = sync.OnceValue(func() map[string]surface.Resource {
	out := map[string]surface.Resource{}
	for _, r := range surface.Resources {
		out[r.Type] = r
	}
	return out
})

// Types lists every resource type with rules, sorted.
func Types() []string { return slices.Sorted(maps.Keys(table)) }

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
// marks it, so it is told by its content until someone edits it. The ping target
// was the gateway's own setting, so it can be anything.
func notMigrated(r map[string]any) bool {
	monitors, _ := r["monitors"].([]any)
	var checks []string
	for _, m := range monitors {
		m, _ := m.(map[string]any)
		target := m["target"]
		if m["type"] == "ICMP" {
			target = ""
		}
		alert, _ := m["alert"].(map[string]any)
		checks = append(checks, fmt.Sprint(m["type"], target, m["domain"], m["interval"], m["time_period"],
			alert["threshold_policy"], alert["latency_threshold"], alert["loss_threshold"], alert["jitter_threshold"]))
	}
	icmp := fmt.Sprint("ICMP", "", nil, 3, 60, "any", nil, 50, nil)
	dns := func(server string) string {
		return fmt.Sprint("DNS", server, "ui.com", 10, 30, "any", 1500, 100, nil)
	}
	return r["name"] != "Custom Verification" || r["monitor_health_type"] != "MAJORITY" ||
		!slices.Equal(checks, []string{icmp, dns("1.1.1.1"), dns("8.8.8.8")})
}

var table = map[string]Policy{
	"unifi_account":           {Adoption: Never}, // deprecated alias of radius_user
	"unifi_acl_rule":          {filter: notPredefined},
	"unifi_ap_group":          {},
	"unifi_bgp":               {Deletion: Ask, Key: []string{"site"}},
	"unifi_client":            {Key: []string{"mac"}, filter: hasFixedIP},
	"unifi_client_qos_rate":   {},
	"unifi_content_filtering": {},
	"unifi_device": {
		Key: []string{"mac"}, NoCreate: true, filter: is("adopted", true),
	},
	"unifi_dhcp_option":     {},
	"unifi_dns_record":      {Key: []string{"name", "record_type"}},
	"unifi_dpi_app":         {},
	"unifi_dpi_group":       {},
	"unifi_dynamic_dns":     {Key: []string{"host_name"}},
	"unifi_firewall_group":  {},
	"unifi_firewall_policy": {filter: noAppTarget},
	// An order is not an object, so nothing in UniFi shows that one is missing.
	"unifi_firewall_policy_order": {
		Adoption: Never,
		Key:      []string{"source_zone_id", "destination_zone_id"},
	},
	"unifi_firewall_rule": {},
	"unifi_firewall_zone": {filter: is("default_zone", false)},
	"unifi_global_config_network": {
		Adoption: Never, Deletion: Ask, Key: []string{"site"},
	},
	"unifi_hotspot_op":      {},
	"unifi_hotspot_package": {},
	"unifi_nat":             {Key: []string{"description"}},
	"unifi_network": {
		filter:    every,
		Backlinks: []string{"firewall_zone_id"},
	},
	"unifi_ospf_router":      {Key: []string{"router_id"}},
	"unifi_port_forward":     {},
	"unifi_port_profile":     {},
	"unifi_power_supervisor": {Adoption: Never, Key: []string{"device_mac"}},
	"unifi_qos_rule":         {filter: notPredefined},
	"unifi_radius_profile":   {},
	"unifi_radius_user":      {},
	"unifi_schedule_task":    {filter: upgradesFirmware},
	"unifi_setting": {
		Adoption: ByGenerate, Deletion: Ask,
		Key: []string{"site"}, filter: every,
	},
	"unifi_site": {Adoption: ByGenerate, Deletion: Ask, filter: every},
	"unifi_site_to_site_vpn": {
		filter: every,
		Match:  map[string][]string{"purpose": {"site-vpn"}, "vpn_type": {"ipsec-vpn"}},
	},
	"unifi_static_route":  {},
	"unifi_traffic_route": {Key: []string{"description"}},
	"unifi_vpn_client": {
		filter: every,
	},
	"unifi_vpn_server": {filter: every},
	"unifi_wan":        {filter: every},
	"unifi_wan_sla":    {filter: notMigrated},
	"unifi_wireguard_peer": {
		Key: []string{"public_key"},
	},
	"unifi_wlan":       {},
	"unifi_wlan_group": {},
}
