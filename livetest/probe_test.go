// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// endpoints are every collection ubitofu lists, and whether no Python read ever
// proved its path: internal/policy and internal/coverage name the same.
var endpoints = []string{
	"rest/account", "rest/channelplan", "rest/dhcpoption", "rest/dpiapp", "rest/dpigroup", "rest/dynamicdns", //nolint:misspell // the controller's path
	"rest/firewallgroup", "rest/firewallrule", "rest/hotspot2conf", "rest/hotspotop", "rest/hotspotpackage",
	"rest/networkconf", "rest/portconf", "rest/portforward", "rest/radiusprofile", "rest/routing", "rest/scheduletask",
	"rest/user", "rest/usergroup", "rest/wlanconf", "rest/wlangroup", "stat/device", "get/setting",
	"v2/acl-rules", "v2/apgroups", "v2/bgp/config", "v2/content-filtering", "v2/device-tags", "v2/firewall-policies",
	"v2/firewall/zone", "v2/global/config/network", "v2/nat", "v2/ospf/router", "v2/power-supervisors", "v2/qos-rules",
	"v2/static-dns", "v2/trafficroutes", "v2/trafficrules", "v2/wan-slas",
}

// answer describes a body by its structure only: key names, never values.
func answer(raw []byte) (string, any) {
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Sprintf("not JSON (%d bytes)", len(raw)), nil
	}
	keys := func(o object) string { return "{" + strings.Join(slices.Sorted(maps.Keys(o)), ",") + "}" }
	list := func(l []any) string {
		if len(l) == 0 {
			return "list of 0"
		}
		first, _ := l[0].(object)
		return fmt.Sprintf("list of %d %s", len(l), keys(first))
	}
	switch v := doc.(type) {
	case []any:
		return "bare " + list(v), v
	case object:
		if data, ok := v["data"].([]any); ok {
			meta, _ := v["meta"].(object)
			return fmt.Sprintf("envelope %s meta%s rc=%v, %s", keys(v), keys(meta), meta["rc"], list(data)), data
		}
		return "object " + keys(v), v
	}
	return fmt.Sprintf("%T", doc), nil
}

func record(t *testing.T, name string, value any) {
	t.Helper()
	data, err := json.MarshalIndent(value, "", " ")
	if err == nil {
		err = os.MkdirAll(artifactRoot, 0o700)
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(artifactRoot, name), data, 0o600)
	}
	if err != nil {
		t.Error(err)
	}
}

// What the controller answers on each path ubitofu lists, and whether ubitofu
// can take it: a list (v2 bare, classic with rc ok), or 404 for not served.
func TestEndpoints(t *testing.T) {
	c := controllers.Controller(t)
	ui := newUI(t, c)
	on := site{t, ui}
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	server := ui.create(t, "rest/networkconf", object{
		"name": "probe-wireguard", "purpose": "remote-user-vpn", "enabled": true, "vpn_type": "wireguard-server",
		"ip_subnet": "10.99.220.1/24", "local_port": 51830, "wireguard_interface": "wan", "wireguard_local_wan_ip": "any",
		"x_wireguard_private_key": base64.StdEncoding.EncodeToString(key.Bytes()),
	})
	on.zone("external")
	seen := map[string]string{}
	paths := map[string]string{"api/self/sites": "api/self/sites"}
	for _, e := range append(slices.Clone(endpoints), "v2/wireguard/"+idOf(server)+"/users?networkId="+idOf(server)) {
		paths[e] = ui.path(e)
	}
	for _, name := range slices.Sorted(maps.Keys(paths)) {
		status, raw, err := ui.send(t.Context(), http.MethodGet, paths[name], nil)
		if err != nil {
			t.Fatalf("GET %s: %v", name, err)
		}
		shape, _ := answer(raw)
		seen[name] = fmt.Sprintf("HTTP %d: %s", status, shape)
		t.Logf("GET %s: %s", name, seen[name])
		classic := !strings.HasPrefix(name, "v2/")
		var takes bool
		switch {
		case status == http.StatusNotFound:
			takes = true
		case !isOK(status):
		case name == "v2/global/config/network":
			takes = strings.HasPrefix(shape, "object ")
		case classic:
			takes = strings.HasPrefix(shape, "envelope ") && strings.Contains(shape, "rc=ok")
		default:
			takes = strings.HasPrefix(shape, "bare list")
		}
		if !takes {
			t.Errorf("ubitofu cannot take GET %s: %s", name, seen[name])
		}
	}
	record(t, "endpoints-"+lineName+".json", seen)
}

// Whether a long collection comes back whole, on both APIs.
func TestPaging(t *testing.T) {
	c := controllers.Controller(t)
	ui := newUI(t, c)
	const n = 210
	for i := range n {
		ui.create(t, firewallGroups.collection, firewallGroups.create(site{t, ui}, fmt.Sprintf("page-%03d", i), i))
		ui.create(t, dnsRecords.collection, dnsRecords.create(site{t, ui}, fmt.Sprintf("page-%03d", i), 1+i%250))
	}
	seen := map[string]string{}
	for _, collection := range []string{firewallGroups.collection, dnsRecords.collection} {
		for _, query := range []string{"", "?limit=10", "?_limit=10&_start=0", "?pageSize=10&pageNumber=0"} {
			status, raw, err := ui.send(t.Context(), http.MethodGet, ui.path(collection)+query, nil)
			if err != nil {
				t.Fatal(err)
			}
			shape, data := answer(raw)
			seen[collection+query] = fmt.Sprintf("HTTP %d: %s", status, shape)
			t.Logf("GET %s%s: %s", collection, query, seen[collection+query])
			if list, _ := data.([]any); query == "" && len(list) != n {
				t.Errorf("GET %s without paging answered %d of %d", collection, len(list), n)
			}
		}
	}
	record(t, "paging-"+lineName+".json", seen)
}

// The vpn_type an IPsec site-to-site network carries, and that ubitofu takes it.
func TestSiteToSiteIPsec(t *testing.T) {
	c := controllers.Controller(t)
	ui := newUI(t, c)
	const key = "livetest-ipsec-shared-key"
	mask(key)
	vpn := ui.create(t, "rest/networkconf", object{
		"name": "alpha-ipsec", "purpose": "site-vpn", "enabled": true, "vpn_type": "ipsec-vpn", "ipsec_interface": "wan",
		"ipsec_peer_ip": "203.0.113.9", "ipsec_key_exchange": "ikev2", "x_ipsec_pre_shared_key": key,
		"remote_vpn_subnets": []string{"192.0.2.0/24"},
	})
	stored := ui.get(t, "rest/networkconf", idOf(vpn))
	_, shown := stored["x_ipsec_pre_shared_key"]
	seen := map[string]any{
		"purpose": stored["purpose"], "vpn_type": stored["vpn_type"], "key_is_shown": shown,
		"fields": slices.Sorted(maps.Keys(stored)),
	}
	t.Logf("stored: %v", seen)
	record(t, "ipsec-"+lineName+".json", seen)
	if stored["vpn_type"] != "ipsec-vpn" {
		t.Errorf("vpn_type = %v; ubitofu matches ipsec-vpn", stored["vpn_type"])
	}
	s := newSandbox(t, c)
	s.Secrets["alpha"] = key
	s.Adopt("reconcile")
	if s.Address("unifi_site_to_site_vpn", idOf(vpn)) == "" {
		t.Errorf("reconcile did not take the IPsec network:\n%s", scrub(s.code()))
	}
}
