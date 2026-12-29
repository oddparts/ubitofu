// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"oddparts.dev/ubitofu/internal/policy"
	"oddparts.dev/ubitofu/internal/report"
)

const (
	provider = "provider \"unifi\" {}\n"
	lanID    = "0123456789abcdef01234567"
	canary   = "canary-secret"
)

// populated is a module with a provider and a site holding several types, with a
// reference between two of them and two secrets.
func populated(t *testing.T) *site {
	s := newSite(t, map[string]string{"main.tf": provider})
	s.api.records = map[string][]object{
		"rest/networkconf":   {{"_id": lanID, "name": "lan", "purpose": "corporate"}},
		"rest/wlanconf":      {{"_id": "w1", "name": "home"}, {"_id": "w2", "name": "guests"}},
		"rest/firewallgroup": {{"_id": "g1", "name": "lab"}},
		"stat/device":        {{"_id": "d1", "mac": "aa:bb:cc:00:00:01", "name": "switch", "adopted": true}},
		"get/setting":        {{"_id": "s1", "key": "mgmt"}},
		"api/self/sites":     {{"_id": "site1", "name": "default", "desc": "Home"}},
	}
	s.world.Reads = map[string]object{
		lanID: {"id": lanID, "name": "lan", "vlan": 10},
		"w1":  {"id": "w1", "name": "home", "network_id": lanID, "passphrase": canary + "-wlan", "hide_ssid": false},
		"w2":  {"id": "w2", "name": "guests", "network_id": lanID},
		"g1":  {"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}},
		"aa:bb:cc:00:00:01": {
			"id": "d1", "mac": "aa:bb:cc:00:00:01", "name": "switch", "uptime": 1,
			"port_override": []any{port(1, "uplink"), port(2, "printer")},
		},
		"default": {"id": "default", "site": "default", "mgmt": object{"led_enabled": true, "ssh_password": canary + "-ssh"}},
		"site1":   {"id": "site1", "name": "default", "description": "Home"},
	}
	s.world.Variables = map[string]struct {
		Value     any
		Sensitive bool
	}{"wlan_home_psk": {canary + "-wlan", true}, "setting_setting_mgmt_ssh_password": {canary + "-ssh", true}}
	return s
}

func generate(t *testing.T, opts Options) report.Report {
	t.Helper()
	rep := Generate(t.Context(), opts)
	unlocked(t, opts.Config.Workdir)
	return rep
}

// applied is the world after tofu has imported everything.
func (s *site) applied() {
	for address, id := range map[string]string{
		"unifi_network.lan": lanID, "unifi_wlan.home": "w1", "unifi_wlan.guests": "w2",
		"unifi_firewall_group.lab": "g1", "unifi_device.switch": "aa:bb:cc:00:00:01",
		"unifi_setting.setting": "default", "unifi_site.default": "site1",
	} {
		s.world.State[address], s.world.Live[address] = s.world.Reads[id], s.world.Reads[id]
	}
}

func TestGenerate(t *testing.T) {
	s := populated(t)
	rep := generate(t, s.options())
	text := human(rep)
	// Exit 3 is for the two variables a person has to set.
	if rep.Err != nil || rep.Exit(false) != 3 || len(rep.Variables) != 2 || len(rep.Refused) != 0 {
		t.Fatalf("%v\n%s", rep.Err, text)
	}
	added := s.read("reconciled_new.tf")
	for _, want := range []string{
		"to = unifi_network.lan", "to = unifi_wlan.home", "to = unifi_wlan.guests", "to = unifi_firewall_group.lab",
		"to = unifi_device.switch", "to = unifi_setting.setting", "to = unifi_site.default",
		"network_id = unifi_network.lan.id", "var.wlan_home_psk", "var.setting_setting_mgmt_ssh_password",
	} {
		if !strings.Contains(added, want) {
			t.Errorf("reconciled_new.tf lacks %q:\n%s\n%s", want, added, text)
		}
	}
	if s.read("main.tf") != provider || !strings.Contains(s.read("COVERAGE.md"), "# Provider coverage") ||
		!strings.Contains(s.read("ubitofu.base.json"), "unifi_setting.setting") {
		t.Errorf("%q", s.snapshot())
	}
	want := []string{"unifi-variables.tf", "reconciled_new.tf", "COVERAGE.md", "ubitofu.base.json"}
	if !slices.Equal(rep.ChangedPaths, want) {
		t.Errorf("changed %v", rep.ChangedPaths)
	}
	if data, err := rep.JSON(); err != nil || !strings.Contains(string(data), `"command":"generate"`) {
		t.Errorf("%v %s", err, data)
	}

	before := s.snapshot()
	unchanged := func(when string) {
		t.Helper()
		rep := run(t, s.options())
		if rep.Err != nil || rep.Exit(false) != 0 {
			t.Fatalf("%s: %v\n%s", when, rep.Err, human(rep))
		}
		for name, was := range before {
			// Applying retires the base file's entries; no other file may move.
			if now := s.read(name); now != was && (when != "applied" || name != "ubitofu.base.json") {
				t.Errorf("%s: %s changed to %q\n%s", when, name, now, human(rep))
			}
		}
		if len(s.snapshot()) != len(before) {
			t.Errorf("%s: %q", when, s.snapshot())
		}
	}
	unchanged("pending")
	s.applied()
	unchanged("applied")
}

// The site and its settings are generate's alone.
func TestReconcileDoesNotAddSettingsOrSites(t *testing.T) {
	s := populated(t)
	rep := run(t, s.options())
	added := s.read("reconciled_new.tf")
	if rep.Err != nil || !strings.Contains(added, "unifi_network.lan") ||
		strings.Contains(added, "unifi_setting") || strings.Contains(added, "unifi_site") {
		t.Errorf("%v\n%s", rep.Err, added)
	}
}

func TestGenerateRefusesAManagedModule(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"a resource": {"main.tf": groups},
		"an import":  {"main.tf": "import {\n  to = unifi_wlan.home\n  id = \"w1\"\n}\n"},
		"JSON":       {"main.tf.json": `{"resource":{"unifi_wlan":{"home":{"name":"home"}}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			s := populated(t)
			for file, text := range files {
				s.put(file, text)
			}
			before := s.snapshot()
			s.api.on = func(path string) { t.Error("read the controller:", path) }
			rep := generate(t, s.options())
			if rep.Err == nil || rep.Exit(false) != 1 || !strings.Contains(rep.Err.Error(), "ubitofu reconcile") {
				t.Errorf("err = %v", rep.Err)
			}
			if got := s.snapshot(); !maps.Equal(got, before) {
				t.Errorf("wrote %q", got)
			}
		})
	}
}

func TestGenerateEmptySite(t *testing.T) {
	s := newSite(t, map[string]string{"main.tf": provider})
	rep := generate(t, s.options())
	if rep.Err != nil || rep.Exit(false) != 0 || rep.Changed || !slices.Equal(rep.ChangedPaths, []string{"COVERAGE.md"}) {
		t.Fatalf("%v %v\n%s", rep.Err, rep.ChangedPaths, human(rep))
	}
	before := s.snapshot()
	if rep := run(t, s.options()); rep.Err != nil || !maps.Equal(s.snapshot(), before) {
		t.Errorf("%v %q", rep.Err, s.snapshot())
	}
}

func TestGenerateStopsWithoutAReadableController(t *testing.T) {
	refused := errors.New("403 Forbidden")
	for name, fail := range map[string]func(*api){
		"login refused": func(a *api) { a.fail["rest/networkconf"] = refused },
		"one refused":   func(a *api) { a.fail["rest/wlanconf"] = refused },
		"unreachable":   func(a *api) { a.fail["get/setting"] = errors.New("connection refused") },
		"malformed":     func(a *api) { a.records["rest/firewallgroup"] = []object{{"name": "no id"}} },
		"networks fail": func(a *api) { a.fail["rest/networkconf"] = errServer },
		"everything fails": func(a *api) {
			for _, typ := range policy.Types() {
				p, _ := policy.For(typ)
				a.fail[p.Endpoint] = errServer
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := populated(t)
			fail(s.api)
			before := s.snapshot()
			rep := generate(t, s.options())
			if rep.Err == nil || rep.Exit(false) != 1 || !maps.Equal(s.snapshot(), before) {
				t.Errorf("err = %v, module %q", rep.Err, s.snapshot())
			}
		})
	}
}

func TestGenerateWithAnUnreadableType(t *testing.T) {
	for endpoint, tt := range map[string]struct{ typ, next string }{
		"rest/wlanconf":          {"unifi_wlan", "Run ubitofu reconcile."},
		"rest/firewallgroup":     {"unifi_firewall_group", "Run ubitofu reconcile."},
		"get/setting":            {"unifi_setting", "generate again"},
		"api/self/sites":         {"unifi_site", "generate again"},
		"v2/api/site/{site}/nat": {"unifi_nat", "Run ubitofu reconcile."},
	} {
		t.Run(endpoint, func(t *testing.T) {
			s := populated(t)
			// An id of the group, which may be the type that cannot be read.
			s.world.Reads["w2"]["network_id"] = "g1"
			s.api.fail[endpoint] = errServer
			rep := generate(t, s.options())
			added, text := s.read("reconciled_new.tf"), human(rep)
			if rep.Err != nil || rep.Exit(false) != 3 {
				t.Fatalf("%v\n%s", rep.Err, text)
			}
			if !strings.Contains(added, "unifi_network") || !strings.Contains(added, "unifi_device") || strings.Contains(added, `"`+tt.typ+`"`) {
				t.Errorf("reconciled_new.tf:\n%s", added)
			}
			if tt.typ == "unifi_firewall_group" && !strings.Contains(added, `= "g1"`) {
				t.Errorf("the id of an unread object was lost:\n%s", added)
			}
			for _, want := range []string{"  " + tt.typ + "\n", "the controller answered 500", tt.next} {
				if !strings.Contains(text, want) {
					t.Errorf("report lacks %q:\n%s", want, text)
				}
			}
			if data, err := rep.JSON(); err != nil || !strings.Contains(string(data), `"reason_code":"listing_failed","address":null,"type":"`+tt.typ+`"`) {
				t.Errorf("%v\n%s", err, data)
			}
		})
	}
}

func TestGenerateKeepsAFileWithItsName(t *testing.T) {
	const mine = "# mine\nresource \"random_pet\" \"a\" {\n  length = 2\n}\n"
	const variables = "variable \"wlan_home_psk\" {\n  sensitive = true\n}\n"
	s := populated(t)
	s.put("reconciled_new.tf", mine)
	s.put("unifi-variables.tf", variables)
	rep := generate(t, s.options())
	if rep.Err != nil {
		t.Fatal(rep.Err)
	}
	added, declared := s.read("reconciled_new.tf"), s.read("unifi-variables.tf")
	if !strings.HasPrefix(added, mine) || !strings.Contains(added, "unifi_network.lan") {
		t.Errorf("reconciled_new.tf:\n%s", added)
	}
	if !strings.HasPrefix(declared, variables) || strings.Count(declared, `"wlan_home_psk"`) != 1 {
		t.Errorf("unifi-variables.tf:\n%s", declared)
	}
}

func TestGenerateRefusedObjects(t *testing.T) {
	s := populated(t)
	s.world.Refuse = []string{"g1", "default"}
	rep := generate(t, s.options())
	text := human(rep)
	added := s.read("reconciled_new.tf")
	if rep.Err != nil || rep.Exit(false) != 3 || !strings.Contains(added, "unifi_network.lan") ||
		strings.Contains(added, "unifi_firewall_group") || strings.Contains(added, "unifi_setting") {
		t.Fatalf("%v\n%s\n%s", rep.Err, added, text)
	}
	for _, want := range []string{
		"cannot import g1", "cannot import default", "then run ubitofu reconcile", "then undo this run's changes",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("report lacks %q:\n%s", want, text)
		}
	}
	// Reconcile lists the group again, never the settings, and changes nothing.
	before := s.snapshot()
	again := run(t, s.options())
	if again.Err != nil || again.Exit(false) != 3 || len(again.Refused) != 1 || !maps.Equal(s.snapshot(), before) {
		t.Errorf("%v %v\n%s", again.Err, again.ChangedPaths, human(again))
	}
}

func TestGenerateLetsNoSecretOut(t *testing.T) {
	for name, fail := range map[string]string{"done": "", "failed": "import"} {
		t.Run(name, func(t *testing.T) {
			s := populated(t)
			s.world.Fail = fail
			rep := generate(t, s.options())
			if (rep.Err != nil) != (fail != "") {
				t.Fatal(rep.Err)
			}
			data, err := rep.JSON()
			if err != nil {
				t.Fatal(err)
			}
			out := []string{human(rep), string(data), strings.Join(s.warnings, "\n")}
			if rep.Err != nil {
				out = append(out, rep.Err.Error())
			}
			out = append(out, slices.Collect(maps.Values(s.snapshot()))...)
			for _, text := range out {
				if strings.Contains(text, "canary") {
					t.Errorf("a secret got out:\n%s", text)
				}
			}
		})
	}
}
