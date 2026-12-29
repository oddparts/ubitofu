// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"fmt"
	"net/http"
	"regexp"
	"testing"
)

// site is one test's site, with the built-in objects new ones refer to.
type site struct {
	t  *testing.T
	ui *UI
}

func (s site) first(collection string, ok func(object) bool) string {
	s.t.Helper()
	for _, o := range s.ui.call(s.t, http.MethodGet, collection, nil) {
		if ok == nil || ok(o) {
			return idOf(o)
		}
	}
	s.t.Fatalf("%s holds nothing usable", collection)
	return ""
}

func (s site) lan() string {
	return s.first("rest/networkconf", func(o object) bool { return o["purpose"] == "corporate" })
}

// zone returns a built-in firewall zone, switching the site to zones if it has none.
func (s site) zone(key string) string {
	s.t.Helper()
	is := func(o object) bool { return o["zone_key"] == key }
	for _, o := range s.ui.call(s.t, http.MethodGet, "v2/firewall/zone", nil) {
		if is(o) {
			return idOf(o)
		}
	}
	s.ui.call(s.t, http.MethodPost, "v2/firewall/migrate", nil)
	return s.first("v2/firewall/zone", is)
}

// kind is how the UI handles one resource type. n tells the objects apart.
type kind struct {
	typ, collection string
	create          func(s site, name string, n int) object
	// edit is what the UI changes, and what the code must then say.
	edit func(n int) (object, []string)
}

func passphrase(name string) string {
	p := "livetest-pass-" + name
	mask(p)
	return p
}

// end is one side of a firewall policy that matches everything in a zone.
func end(zone string) object {
	return object{"zone_id": zone, "matching_target": "ANY", "port_matching_type": "ANY", "match_opposite_ports": false}
}

func monitors(target string, latency int) []object {
	return []object{{
		"type": "ICMP", "target": target, "interval": 10, "time_period": 60,
		"alert": object{"threshold_policy": "any", "latency_threshold": latency, "loss_threshold": 5},
	}, {
		"type": "DNS", "target": "198.51.100.53", "domain": "example.com", "interval": 10, "time_period": 60,
		"alert": object{"threshold_policy": "any", "loss_threshold": 20},
	}}
}

func says(attr, value string) string {
	return `(?m)^\s*` + attr + `\s*=\s*"` + regexp.QuoteMeta(value) + `"`
}

func renamed(n int) (object, []string) {
	name := fmt.Sprintf("renamed-%d", n)
	return object{"name": name}, []string{says("name", name)}
}

var (
	networks = kind{"unifi_network", "rest/networkconf", func(_ site, name string, n int) object {
		return object{
			"name": name, "purpose": "corporate", "vlan_enabled": true, "vlan": 200 + n,
			"ip_subnet": fmt.Sprintf("10.99.%d.1/24", 200+n), "dhcpd_enabled": false,
		}
	}, renamed}

	wlans = kind{"unifi_wlan", "rest/wlanconf", func(s site, name string, _ int) object {
		return object{
			"name": name, "enabled": true, "security": "wpapsk", "wpa_mode": "wpa2", "wpa_enc": "ccmp",
			"x_passphrase": passphrase(name), "ap_group_ids": []string{s.first("v2/apgroups", nil)}, "ap_group_mode": "all",
			"networkconf_id": s.lan(), "usergroup_id": s.first("rest/usergroup", nil), "wlan_bands": []string{"2g", "5g"},
		}
	}, renamed}

	firewallGroups = kind{"unifi_firewall_group", "rest/firewallgroup", func(_ site, name string, n int) object {
		return object{"name": name, "group_type": "address-group", "group_members": []string{fmt.Sprintf("10.0.%d.1", n)}}
	}, func(n int) (object, []string) {
		p, want := renamed(n)
		member := fmt.Sprintf("10.0.%d.99", n)
		p["group_members"] = []string{fmt.Sprintf("10.0.%d.1", n), member}
		return p, append(want, regexp.QuoteMeta(`"`+member+`"`))
	}}

	zones = kind{"unifi_firewall_zone", "v2/firewall/zone", func(s site, name string, _ int) object {
		s.zone("external")
		return object{"name": name, "network_ids": []string{}}
	}, renamed}

	policies = kind{"unifi_firewall_policy", "v2/firewall-policies", func(s site, name string, n int) object {
		return object{
			"name": name, "action": "BLOCK", "enabled": true, "ip_version": "BOTH", "protocol": "all", "logging": false,
			"create_allow_respond": false, "connection_state_type": "ALL", "connection_states": []string{},
			"match_ip_sec": false, "match_opposite_protocol": false, "icmp_typename": "ANY", "icmp_v6_typename": "ANY",
			"schedule": object{"mode": "ALWAYS"}, "source": end(s.zone("internal")), "destination": end(s.zone("external")),
		}
	}, func(n int) (object, []string) {
		p, want := renamed(n)
		p["logging"] = true
		return p, append(want, `(?m)^\s*logging\s*=\s*true`)
	}}

	portForwards = kind{"unifi_port_forward", "rest/portforward", func(_ site, name string, n int) object {
		return object{
			"name": name, "enabled": true, "fwd": "192.168.1.51", "fwd_port": "81", "dst_port": fmt.Sprint(7000 + n),
			"proto": "tcp", "pfwd_interface": "wan", "src": "any",
		}
	}, func(n int) (object, []string) {
		ip := fmt.Sprintf("192.168.1.%d", 60+n)
		return object{"fwd": ip}, []string{says("ip", ip)}
	}}

	clients = kind{"unifi_client", "rest/user", func(s site, name string, n int) object {
		return object{
			"name": name, "mac": fmt.Sprintf("02:00:5e:10:00:%02x", n), "use_fixedip": true,
			"network_id": s.lan(), "fixed_ip": fmt.Sprintf("192.168.1.%d", 100+n),
		}
	}, func(n int) (object, []string) {
		ip := fmt.Sprintf("192.168.1.%d", 150+n)
		return object{"fixed_ip": ip}, []string{says("fixed_ip", ip)}
	}}

	dnsRecords = kind{"unifi_dns_record", "v2/static-dns", func(_ site, name string, n int) object {
		return object{"key": name + ".example.test", "record_type": "A", "value": fmt.Sprintf("10.0.0.%d", n), "enabled": true}
	}, func(n int) (object, []string) {
		ip := fmt.Sprintf("10.0.9.%d", n)
		return object{"value": ip}, []string{says("value", ip)}
	}}

	portProfiles = kind{"unifi_port_profile", "rest/portconf", func(s site, name string, _ int) object {
		return object{"name": name, "forward": "all", "native_networkconf_id": s.lan()}
	}, renamed}

	aclRules = kind{"unifi_acl_rule", "v2/acl-rules", func(s site, name string, n int) object {
		return object{
			"name": name, "enabled": true, "type": "IPV4", "action": "BLOCK", "acl_index": n, "ip_acl_protocol": "TCP",
			"specific_enforcers": []string{}, "traffic_source": object{"type": "NETWORK", "network_ids": []string{s.lan()}},
			"traffic_destination": object{"type": "IP_OR_SUBNET", "ips_or_subnets": []string{fmt.Sprintf("192.0.2.%d", n)}},
		}
	}, func(int) (object, []string) {
		return object{"action": "ALLOW", "acl_index": 20}, []string{
			says("action", "ALLOW"), `(?m)^\s*rule_index\s*=\s*20$`, `network_ids\s*=\s*\[unifi_network\.`,
		}
	}}

	qosRules = kind{"unifi_qos_rule", "v2/qos-rules", func(s site, name string, n int) object {
		return object{
			"name": name, "enabled": true, "objective": "LIMIT", "download_limit_kbps": 1000 * n, "download_burst": "OFF",
			"upload_burst": "OFF", "schedule": object{"mode": "ALWAYS", "time_all_day": false},
			"source":      object{"matching_target": "NETWORK", "network_ids": []string{s.lan()}},
			"destination": object{"matching_target": "ANY", "port_matching_type": "ANY"},
		}
	}, func(int) (object, []string) {
		return object{"download_limit_kbps": 7000, "download_burst": "SHORT"}, []string{
			`(?m)^\s*download_limit_kbps\s*=\s*7000$`, says("download_burst", "SHORT"), `network_ids\s*=\s*\[unifi_network\.`,
		}
	}}

	wanSLAs = kind{"unifi_wan_sla", "v2/wan-slas", func(_ site, name string, n int) object {
		return object{"name": name, "monitor_health_type": "ALL", "monitors": monitors(fmt.Sprintf("192.0.2.%d", n), 100)}
	}, func(n int) (object, []string) {
		return object{"monitors": monitors(fmt.Sprintf("192.0.2.%d", n), 250)}, []string{`latency_threshold\s*=\s*250`}
	}}

	allKinds = []kind{
		networks, wlans, firewallGroups, zones, policies, portForwards, clients, dnsRecords, portProfiles, aclRules, qosRules, wanSLAs,
	}
)

// importID is what the module imports an object of this kind by.
func (k kind) importID(o object) string {
	if k.typ == "unifi_client" {
		mac, _ := o["mac"].(string)
		return mac
	}
	return idOf(o)
}

func (k kind) add(s site, name string, n int) object {
	s.t.Helper()
	return s.ui.create(s.t, k.collection, k.create(s, name, n))
}

func (k kind) delete(s site, o object) {
	s.t.Helper()
	if k.typ == "unifi_client" {
		s.ui.call(s.t, http.MethodPost, "cmd/stamgr", object{"cmd": "forget-sta", "macs": []any{o["mac"]}})
		return
	}
	s.ui.remove(s.t, k.collection, idOf(o))
}
