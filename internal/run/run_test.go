// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/config"
	"oddparts.dev/ubitofu/internal/report"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

const groups = `resource "unifi_firewall_group" "lab" {
  name    = "lab"
  members = ["10.0.0.1"] # the bench
}

resource "unifi_firewall_group" "dmz" {
  name = "dmz"
}
`

const devices = `locals {
  uplink = "uplink"
}

resource "unifi_device" "sw" {
  mac = "AA:BB:CC:00:00:01"

  port_override {
    index = 1
    name  = local.uplink
  }
  port_override {
    index = 2
    name  = "printer"
  }
}
`

const gone = `resource "unifi_firewall_group" "old" {
  name = "old"
}

import {
  to = unifi_firewall_group.old
  id = "g3"
}
`

func port(index int, name string) object {
	return object{"index": index, "name": name, "poe_mode": "auto", "state": "up"}
}

// lab is a module with a UI edit, a UI deletion, an edit that cannot be made
// and a new object.
func lab(t *testing.T) *site {
	s := newSite(t, map[string]string{"main.tf": groups + "\n" + devices, "old.tf": gone})
	s.has("unifi_firewall_group.lab", object{"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}})
	s.has("unifi_firewall_group.dmz", object{"id": "g2", "name": "dmz"})
	s.has("unifi_firewall_group.old", object{"id": "g3", "name": "old"})
	s.has("unifi_device.sw", object{
		"id": "d1", "mac": "AA:BB:CC:00:00:01", "name": nil, "uptime": 1,
		"port_override": []any{port(1, "uplink"), port(2, "printer")},
	})
	s.api.records["stat/device"][0]["mac"] = "aa:bb:cc:00:00:01"
	s.ui("unifi_firewall_group.lab", "name", "lab2")
	s.ui("unifi_firewall_group.lab", "members", []any{"10.0.0.1", "10.0.0.2"})
	s.ui("unifi_device.sw", "name", "switch")
	s.ui("unifi_device.sw", "port_override", []any{port(1, "trunk"), port(2, "scanner"), port(3, "camera")})
	s.gone("unifi_firewall_group.old")
	s.api.records["rest/wlanconf"] = []object{{"_id": "w9", "name": "guests"}}
	s.world.Reads = map[string]object{"w9": {"id": "w9", "name": "guests", "network_id": nil, "hide_ssid": true}}
	return s
}

func run(t *testing.T, opts Options) report.Report {
	t.Helper()
	rep := Reconcile(t.Context(), opts)
	unlocked(t, opts.Config.Workdir)
	return rep
}

func unlocked(t *testing.T, dir string) {
	t.Helper()
	next, err := tofu.Open(dir)
	// The kernel closes a killed tofu's files a moment later.
	for deadline := time.Now().Add(5 * time.Second); err != nil && time.Now().Before(deadline); next, err = tofu.Open(dir) {
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("still locked: %v", err)
	}
	_ = next.Close()
}

func human(rep report.Report) string { return string(rep.Human()) }

func TestReconcile(t *testing.T) {
	s := lab(t)
	rep := run(t, s.options())
	if rep.Err != nil {
		t.Fatal(rep.Err)
	}
	main := s.read("main.tf")
	for _, want := range []string{
		`name    = "lab2"`, `members = ["10.0.0.1", "10.0.0.2"] # the bench`,
		// The device's port name is a local, so none of the device is written.
		`name  = "printer"`,
	} {
		if !strings.Contains(main, want) {
			t.Errorf("main.tf lacks %q:\n%s", want, main)
		}
	}
	for _, unwanted := range []string{"scanner", "camera", `"switch"`} {
		if strings.Contains(main, unwanted) {
			t.Errorf("main.tf has %q of the refused device:\n%s", unwanted, main)
		}
	}
	if old := s.read("old.tf"); old != "" {
		t.Errorf("old.tf = %q", old)
	}
	captures := s.read("ubitofu.base.json")
	if !strings.Contains(captures, "unifi_firewall_group.lab") || strings.Contains(captures, "unifi_device") {
		t.Errorf("base:\n%s", captures)
	}
	if !strings.Contains(s.read("COVERAGE.md"), "# Provider coverage") {
		t.Error("no COVERAGE.md")
	}
	want := []string{"main.tf", "reconciled_new.tf", "old.tf", "COVERAGE.md", "ubitofu.base.json"}
	if !slices.Equal(rep.ChangedPaths, want) || !rep.Changed || !rep.CoverageChanged {
		t.Errorf("changed %v %v %v", rep.ChangedPaths, rep.Changed, rep.CoverageChanged)
	}
	text := human(rep)
	for _, want := range []string{
		"unifi_device.sw", "computed by an expression", "main.tf:", "another item that needs you", `id "w9"`,
		"New in UniFi. Added to the code.", "(reconciled_new.tf:", "Deleted in UniFi. Removed from the code.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("report lacks %q:\n%s", want, text)
		}
	}
	if rep.Exit(false) != 3 {
		t.Errorf("exit %d", rep.Exit(false))
	}
}

func TestDryRunSaysWhatTheRunThenDoes(t *testing.T) {
	s := lab(t)
	s.put(".ubitofu-tmp-left", "left by a killed run")
	before := s.snapshot()
	opts := s.options()
	opts.DryRun = true
	dry := run(t, opts)
	if got := s.snapshot(); !maps.Equal(got, before) {
		t.Errorf("a dry run wrote: %v", got)
	}
	opts.DryRun = false
	done := run(t, opts)
	if dry.Err != nil || done.Err != nil {
		t.Fatal(dry.Err, done.Err)
	}
	after := s.snapshot()
	var differ []string
	for name := range after {
		if before[name] != after[name] {
			differ = append(differ, name)
		}
	}
	slices.Sort(differ)
	if want := slices.Sorted(slices.Values(dry.ChangedPaths)); !slices.Equal(differ, want) {
		t.Errorf("the dry run said %v, the run changed %v", want, differ)
	}
	if _, ok := after[".ubitofu-tmp-left"]; ok {
		t.Error("a killed run's file is still there")
	}
	dry.DryRun = false
	a, err := dry.JSON()
	if err != nil {
		t.Fatal(err)
	}
	b, err := done.JSON()
	if err != nil {
		t.Fatal(err)
	}
	// Only the wording of what was or would be done differs.
	plain := strings.NewReplacer("Would be written to", "Written to", "Would be removed from", "Removed from",
		"to write to the code", "written to the code", "written to the code", "written to the code")
	if x, y := plain.Replace(string(a)), plain.Replace(string(b)); x != y {
		t.Errorf("reports differ:\n%s\n%s", x, y)
	}
}

func TestRunningTwiceWritesOnce(t *testing.T) {
	s := lab(t)
	if rep := run(t, s.options()); rep.Err != nil {
		t.Fatal(rep.Err)
	}
	before := s.snapshot()
	opts := s.options()
	opts.writeFile = func(target string, _ []byte, _ fs.FileMode) (string, error) {
		t.Error("wrote", target)
		return "", errors.New("no")
	}
	rep := run(t, opts)
	if rep.Err != nil || rep.Changed || rep.CoverageChanged || len(rep.ChangedPaths) != 0 {
		t.Errorf("%v %v %v", rep.Err, rep.ChangedPaths, human(rep))
	}
	if !maps.Equal(s.snapshot(), before) {
		t.Error("the second run changed the module")
	}
}

// A second UI edit before apply is still a UI edit, not a conflict.
func TestCaptureIsRememberedUntilApplied(t *testing.T) {
	s := newSite(t, map[string]string{"main.tf": groups})
	s.has("unifi_firewall_group.lab", object{"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}})
	s.has("unifi_firewall_group.dmz", object{"id": "g2", "name": "dmz"})
	for _, name := range []string{"second", "third", "lab"} {
		s.ui("unifi_firewall_group.lab", "name", name)
		rep := run(t, s.options())
		if rep.Err != nil || rep.Exit(false) != 0 || !strings.Contains(s.read("main.tf"), `= "`+name+`"`) {
			t.Fatalf("%s: %v\n%s\n%s", name, rep.Err, human(rep), s.read("main.tf"))
		}
	}
	// Applied: the entry goes.
	s.ui("unifi_firewall_group.lab", "name", "fourth")
	run(t, s.options())
	s.world.State["unifi_firewall_group.lab"] = s.world.Live["unifi_firewall_group.lab"]
	rep := run(t, s.options())
	if rep.Changed || rep.Exit(true) != 0 || !strings.HasPrefix(human(rep), "ubitofu.base.json was updated.") {
		t.Errorf("dropping an applied entry reads as drift:\n%s", human(rep))
	}
	if got := s.read("ubitofu.base.json"); strings.Contains(got, "fourth") {
		t.Errorf("base kept an applied entry:\n%s", got)
	}
}

// A tofu apply -refresh-only takes UniFi's second edit into the state, so state
// and UniFi agree against the code, as they do for a code change.
func TestARefreshDoesNotTurnAUIEditIntoACodeChange(t *testing.T) {
	s := newSite(t, map[string]string{"main.tf": groups})
	s.has("unifi_firewall_group.lab", object{"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}})
	s.has("unifi_firewall_group.dmz", object{"id": "g2", "name": "dmz"})
	s.ui("unifi_firewall_group.lab", "name", "captured")
	run(t, s.options())
	s.ui("unifi_firewall_group.lab", "name", "newer")
	s.world.State["unifi_firewall_group.lab"] = s.world.Live["unifi_firewall_group.lab"]
	opts := s.options()
	opts.DryRun = true
	if rep := run(t, opts); rep.Exit(true) != 3 || !strings.Contains(human(rep), "were both changed") {
		t.Errorf("an apply may put back the captured name: exit %d\n%s", rep.Exit(true), human(rep))
	}
}

// The name waits to be applied. What the saved plan was made against has to hold
// for the whole object, because the apply writes all of it.
func TestASavedPlanIsCheckedAgainstUniFi(t *testing.T) {
	const wlan = "resource \"unifi_wlan\" \"home\" {\n  name       = \"new\"\n  passphrase = var.key\n}\n"
	for name, c := range map[string]struct {
		after func(*site)
		want  string
	}{
		"nothing moved":    {func(*site) {}, ""},
		"the same setting": {func(s *site) { s.ui("unifi_wlan.home", "name", "newer") }, "unifi_wlan.home"},
		"already applied":  {func(s *site) { s.ui("unifi_wlan.home", "name", "new") }, "unifi_wlan.home"},
		"another setting":  {func(s *site) { s.ui("unifi_wlan.home", "hide_ssid", true) }, "hide_ssid"},
		"a secret":         {func(s *site) { s.ui("unifi_wlan.home", "passphrase", "rotated-secret") }, "passphrase"},
		"deleted":          {func(s *site) { s.gone("unifi_wlan.home") }, "unifi_wlan.home"},
		"taken into the state": {func(s *site) {
			s.ui("unifi_wlan.home", "hide_ssid", true)
			s.world.State["unifi_wlan.home"] = s.world.Live["unifi_wlan.home"]
		}, "hide_ssid"},
		"different code": {func(s *site) { s.put("main.tf", strings.Replace(s.read("main.tf"), `= "new"`, `= "third"`, 1)) }, "other code"},
		"reverted code":  {func(s *site) { s.put("main.tf", strings.Replace(s.read("main.tf"), `= "new"`, `= "old"`, 1)) }, "other code"},
		"an obsolete delete": {func(s *site) {
			s.put("back.tf", "resource \"unifi_network\" \"back\" {\n  name = \"back\"\n}\n")
		}, "other code"},
		"a value no longer known": {func(s *site) { s.put("main.tf", strings.Replace(s.read("main.tf"), "var.key", "null", 1)) }, "other code"},
		"another value of a variable": {func(s *site) {
			key := s.world.Variables["key"]
			key.Value = "other-secret"
			s.world.Variables["key"] = key
		}, "passphrase"},
		"another time":        {func(s *site) { s.world.Now = "20260801" }, "unifi_network.dated"},
		"a statistic":         {func(s *site) { s.ui("unifi_device.sw", "uptime", 99) }, ""},
		"an unchanged object": {func(s *site) { s.ui("unifi_firewall_group.dmz", "note", "x") }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSite(t, map[string]string{"main.tf": groups + wlan + "resource \"unifi_device\" \"sw\" {\n  mac  = \"aa:bb:cc:00:00:01\"\n  name = \"new\"\n}\n" +
				"variable \"key\" {\n  sensitive = true\n}\n"})
			s.world.Variables = map[string]struct {
				Value     any
				Sensitive bool
			}{"key": {"first-secret", true}}
			s.has("unifi_firewall_group.lab", object{"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}})
			s.has("unifi_firewall_group.dmz", object{"id": "g2", "name": "dmz", "site": "default", "type": "address-group", "note": nil, "members": nil})
			s.has("unifi_wlan.home", object{"id": "w1", "name": "old", "passphrase": "first-secret", "hide_ssid": false})
			s.has("unifi_device.sw", object{"id": "d1", "mac": "aa:bb:cc:00:00:01", "name": "old", "uptime": 1, "port_override": []any{}})
			s.has("unifi_network.back", object{"id": "n1", "name": "back", "vlan": nil})
			s.has("unifi_network.dated", object{"id": "n2", "name": "net-20260701", "vlan": nil})
			s.put("dated.tf", "locals {\n  day = plantimestamp()\n}\nresource \"unifi_network\" \"dated\" {\n  name = \"net-${local.day}\"\n}\n")
			s.world.Now = "20260731"
			opts := s.options()
			saved := filepath.Join(t.TempDir(), "saved")
			cmd := exec.Command(opts.TofuBinary, "plan", "-out="+saved)
			cmd.Dir, cmd.Env = s.dir, opts.TofuEnv
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			c.after(s)
			opts = s.options()
			opts.DryRun, opts.SavedPlan = true, saved
			rep := run(t, opts)
			text := human(rep)
			if c.want == "other code" {
				if rep.Err == nil || !strings.Contains(rep.Err.Error(), c.want) {
					t.Errorf("not refused: %v\n%s", rep.Err, text)
				}
				return
			}
			if rep.Err != nil {
				t.Fatal(rep.Err)
			}
			if stale := strings.Contains(text, "since the saved plan was made"); stale != (c.want != "") || !strings.Contains(text, c.want) {
				t.Errorf("want %q refused, got exit %d\n%s", c.want, rep.Exit(true), text)
			}
			if c.want != "" && rep.Exit(true) != 3 || strings.Contains(text, "-secret") {
				t.Errorf("exit %d\n%s", rep.Exit(true), text)
			}
		})
	}
}

// Before its import is applied, a new object gains the same setting in the code
// and in UniFi. The adoption saw neither.
func TestAdoptionRemembersWhatUniFiLacked(t *testing.T) {
	s := newSite(t, nil)
	s.api.records["rest/firewallgroup"] = []object{{"_id": "g1", "name": "lab"}}
	s.world.Reads = map[string]object{"g1": {"id": "g1", "name": "lab", "type": "address-group", "note": nil, "members": nil}}
	run(t, s.options())
	code := s.read("reconciled_new.tf")
	noted := strings.Replace(code, `= "lab"`, "= \"lab\"\n  note = \"office\"", 1)
	s.put("reconciled_new.tf", noted)
	if rep := run(t, s.options()); rep.Err != nil || rep.Exit(false) != 0 || s.read("reconciled_new.tf") != noted {
		t.Fatalf("a note added in the code alone: %v\n%s", rep.Err, human(rep))
	}
	s.world.Reads["g1"]["note"] = "attic"
	if rep := run(t, s.options()); rep.Exit(false) != 3 || !strings.Contains(human(rep), "were both changed") {
		t.Errorf("exit %d\n%s\n%s", rep.Exit(false), human(rep), s.read("ubitofu.base.json"))
	}
}

// Until a pending import is applied, an unrecorded setting written in code
// while UniFi holds another value is a conflict.
func TestASettingWrittenBeforeTheImportIsApplied(t *testing.T) {
	for line, exit := range map[string]int{"": 0, `note = "from-ui"`: 0, `note = "from-code"`: 3} {
		t.Run(line, func(t *testing.T) {
			s := newSite(t, map[string]string{
				"main.tf": "import {\n  to = unifi_firewall_group.lab\n  id = \"g1\"\n}\n\nresource \"unifi_firewall_group\" \"lab\" {\n  name = \"lab\"\n  type = \"address-group\"\n  " + line + "\n}\n",
				"ubitofu.base.json": `{"version": 1, "adopted": [{"address": "unifi_firewall_group.lab", "unrecorded": ["id", "note"]}], "entries": [
					{"address": "unifi_firewall_group.lab", "path": "name", "captured": "lab"}, {"address": "unifi_firewall_group.lab", "path": "type", "captured": "address-group"}]}`,
			})
			s.api.records["rest/firewallgroup"] = []object{{"_id": "g1", "name": "lab", "note": "from-ui"}}
			s.world.Reads = map[string]object{"g1": {"id": "g1", "name": "lab", "type": "address-group", "note": "from-ui", "members": nil}}
			opts := s.options()
			opts.DryRun = true
			if rep := run(t, opts); rep.Err != nil || rep.Exit(false) != exit {
				t.Errorf("%v, exit %d, want %d\n%s", rep.Err, rep.Exit(false), exit, human(rep))
			}
		})
	}
}

func TestEditsThroughBlocksDataAndOmissions(t *testing.T) {
	s := newSite(t, map[string]string{"main.tf": `resource "unifi_device" "sw" {
  mac = "aa:bb:cc:00:00:01"

  port_override {
    index = 1
    name  = "uplink"
  }
  port_override {
    index = 2
    name  = "printer"
  }
}

data "unifi_network" "lan" {}

resource "unifi_wlan" "home" {
  name       = "home"
  network_id = data.unifi_network.lan.id
}

resource "unifi_wlan" "office" {
  name = "office"

  lifecycle {
    ignore_changes = [name]
  }
}
`})
	s.has("unifi_device.sw", object{
		"id": "d1", "mac": "aa:bb:cc:00:00:01", "name": "switch", "uptime": 1,
		"port_override": []any{port(1, "uplink"), port(2, "printer")},
	})
	s.world.Data["data.unifi_network.lan"] = object{"id": "net-1"}
	s.has("unifi_wlan.home", object{"id": "w1", "name": "home", "network_id": "net-1", "hide_ssid": nil})
	s.has("unifi_wlan.office", object{"id": "w2", "name": "office", "network_id": nil, "hide_ssid": nil})
	// Port 2 goes and port 3 appears; computed members stay out of the code.
	s.ui("unifi_device.sw", "port_override", []any{port(1, "uplink"), port(3, "camera")})
	s.ui("unifi_device.sw", "uptime", 2)
	s.ui("unifi_wlan.home", "network_id", "net-2")
	s.ui("unifi_wlan.office", "name", "renamed")
	rep := run(t, s.options())
	if rep.Err != nil || rep.Exit(false) != 0 {
		t.Fatalf("%v\n%s", rep.Err, human(rep))
	}
	main := s.read("main.tf")
	for _, want := range []string{"index    = 3", `name     = "camera"`, `network_id = "net-2"`, `name = "office"`} {
		if !strings.Contains(main, want) {
			t.Errorf("main.tf lacks %q:\n%s\n%s", want, main, human(rep))
		}
	}
	for _, unwanted := range []string{"printer", "state", "uptime", "renamed"} {
		if strings.Contains(main, unwanted) {
			t.Errorf("main.tf has %q:\n%s", unwanted, main)
		}
	}
}

func TestDeletionBrakeAndAllowDelete(t *testing.T) {
	s := newSite(t, map[string]string{"old.tf": gone})
	s.has("unifi_firewall_group.old", object{"id": "g3", "name": "old"})
	s.gone("unifi_firewall_group.old")
	before := s.snapshot()
	opts := s.options()
	rep := run(t, opts)
	if rep.Err != nil || rep.Exit(false) != 3 || s.read("old.tf") != before["old.tf"] {
		t.Fatalf("%v\n%s", rep.Err, human(rep))
	}
	opts.AllowDelete = []string{"unifi_firewall_group.odl"}
	if rep = run(t, opts); rep.Err != nil || rep.Exit(false) != 3 {
		t.Fatalf("%v\n%s", rep.Err, human(rep))
	}
	const want = "--allow-delete unifi_firewall_group.odl: no deletion in UniFi is waiting for that address"
	if !slices.Equal(s.warnings, []string{want}) {
		t.Errorf("warnings %q", s.warnings)
	}
	s.warnings = nil
	opts = s.options()
	opts.AllowDelete = []string{"unifi_firewall_group.old"}
	if rep = run(t, opts); rep.Err != nil || rep.Exit(false) != 0 || s.read("old.tf") != "" || len(s.warnings) != 0 {
		t.Fatalf("%v %q\n%s", rep.Err, s.warnings, human(rep))
	}
}

// The rest of a batch stays held in the runs after some of it was released.
func TestReleasingOneDeletionDoesNotReleaseTheNextRun(t *testing.T) {
	s := newSite(t, nil)
	var code strings.Builder
	for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
		fmt.Fprintf(&code, "resource \"unifi_firewall_group\" %q {\n  name = %q\n}\n", name, name)
		s.has("unifi_firewall_group."+name, object{"id": name, "name": name})
	}
	s.put("main.tf", code.String())
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		s.gone("unifi_firewall_group." + name)
	}
	opts := s.options()
	opts.AllowDelete = []string{"unifi_firewall_group.a"}
	run(t, opts)
	delete(s.world.State, "unifi_firewall_group.a") // applied
	rep := run(t, s.options())
	if n := strings.Count(s.read("main.tf"), "resource"); n != 5 || rep.Exit(false) != 3 {
		t.Errorf("%d groups are left, want 5: exit %d\n%s", n, rep.Exit(false), human(rep))
	}
}

func TestDeletionOfAnEditedObject(t *testing.T) {
	s := newSite(t, map[string]string{"main.tf": groups})
	s.has("unifi_firewall_group.lab", object{"id": "g1", "name": "lab", "members": []any{"10.0.0.9"}})
	s.has("unifi_firewall_group.dmz", object{"id": "g2", "name": "dmz"})
	s.gone("unifi_firewall_group.lab")
	rep := run(t, s.options())
	if rep.Exit(false) != 3 || s.read("main.tf") != groups || !strings.Contains(human(rep), "since the last apply (members)") {
		t.Errorf("exit %d\n%s", rep.Exit(false), human(rep))
	}
	opts := s.options()
	opts.AllowDelete = []string{"unifi_firewall_group.lab"}
	if rep := run(t, opts); rep.Exit(false) != 0 || strings.Contains(s.read("main.tf"), "lab") {
		t.Errorf("released: exit %d\n%s", rep.Exit(false), human(rep))
	}
}

func TestDeletionLimitComesFromTheConfig(t *testing.T) {
	s := newSite(t, map[string]string{"old.tf": gone})
	s.has("unifi_firewall_group.old", object{"id": "g3", "name": "old"})
	s.gone("unifi_firewall_group.old")
	opts := s.options()
	opts.Config.DeletionLimit = 1
	if out := human(run(t, opts)); !strings.Contains(out, "over the limit of 1") {
		t.Error(out)
	}
}

func TestListingThatProvesNothingDeletesNothing(t *testing.T) {
	managed := func() *site {
		s := newSite(t, map[string]string{"main.tf": groups})
		s.has("unifi_firewall_group.lab", object{"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}})
		s.has("unifi_firewall_group.dmz", object{"id": "g2", "name": "dmz"})
		return s
	}
	for name, breaks := range map[string]func(*site){
		"listing fails": func(s *site) {
			s.gone("unifi_firewall_group.lab")
			s.api.fail["rest/firewallgroup"] = errors.New("503")
		},
		"not served": func(s *site) {
			s.gone("unifi_firewall_group.lab")
			s.api.fail["rest/firewallgroup"] = errNotFound
		},
		"server error": func(s *site) {
			s.gone("unifi_firewall_group.lab")
			s.api.fail["rest/firewallgroup"] = errServer
		},
		"another site": func(s *site) {
			s.world.State["unifi_firewall_group.lab"]["site"] = "elsewhere"
			s.gone("unifi_firewall_group.lab")
		},
		"still listed": func(s *site) { delete(s.world.Live, "unifi_firewall_group.lab") },
	} {
		t.Run(name, func(t *testing.T) {
			s := managed()
			breaks(s)
			rep := run(t, s.options())
			if got := s.read("main.tf"); got != groups {
				t.Errorf("main.tf:\n%s", got)
			}
			if rep.Exit(false) == 0 {
				t.Errorf("exit 0:\n%s", human(rep))
			}
		})
	}
}

// One type fails to list while others change, and is right again in the next run.
func TestUnreadableTypeAndRecovery(t *testing.T) {
	var old strings.Builder
	s := newSite(t, map[string]string{"main.tf": groups})
	s.has("unifi_firewall_group.lab", object{"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}})
	s.has("unifi_firewall_group.dmz", object{"id": "g2", "name": "dmz"})
	for _, name := range []string{"a", "b", "c", "d"} {
		fmt.Fprintf(&old, "resource \"unifi_firewall_group\" %q {\n  name = %q\n}\n", name, name)
		s.has("unifi_firewall_group."+name, object{"id": name, "name": name})
	}
	s.put("old.tf", old.String())
	s.put("wlan.tf", "resource \"unifi_wlan\" \"home\" {\n  name = \"home\"\n}\n"+
		"resource \"unifi_wlan\" \"attic\" {\n  name = \"attic\"\n}\n")
	s.has("unifi_wlan.home", object{"id": "w1", "name": "home"})
	s.has("unifi_wlan.attic", object{"id": "w2", "name": "attic"})
	s.ui("unifi_firewall_group.dmz", "name", "captured")
	if rep := run(t, s.options()); rep.Err != nil || rep.Exit(false) != 0 {
		t.Fatalf("%v\n%s", rep.Err, human(rep))
	}
	base, code := s.read("ubitofu.base.json"), s.read("main.tf")

	// Five groups and a WLAN are gone.
	for _, name := range []string{"lab", "a", "b", "c", "d"} {
		s.gone("unifi_firewall_group." + name)
	}
	s.gone("unifi_wlan.attic")
	s.ui("unifi_wlan.home", "name", "house")
	s.api.fail["rest/firewallgroup"] = errServer
	rep := run(t, s.options())
	if rep.Err != nil || rep.Exit(false) != 3 {
		t.Fatalf("%v\n%s", rep.Err, human(rep))
	}
	if s.read("main.tf") != code || s.read("old.tf") != old.String() {
		t.Errorf("groups were edited:\n%s\n%s", s.read("main.tf"), s.read("old.tf"))
	}
	// Edits elsewhere are captured. A deletion waits until everything can be read.
	if wlan := s.read("wlan.tf"); !strings.Contains(wlan, `"house"`) || !strings.Contains(wlan, "attic") {
		t.Errorf("want the edit and not the deletion:\n%s", wlan)
	}
	var kept baseFile
	if err := json.Unmarshal([]byte(s.read("ubitofu.base.json")), &kept); err != nil || !kept.has("unifi_firewall_group.dmz") {
		t.Errorf("the base file lost the capture:\n%s\nwas\n%s", s.read("ubitofu.base.json"), base)
	}
	if md := s.read("COVERAGE.md"); !strings.Contains(md, "resource unifi_firewall_group: GET api/s/default/rest/firewallgroup: the controller answered 500") {
		t.Errorf("COVERAGE.md:\n%s", md)
	}
	// Nothing is left to capture, but it is still not in sync.
	if rep := run(t, s.options()); rep.Err != nil || rep.Exit(false) != 3 || rep.Exit(true) != 3 {
		t.Errorf("%v\n%s", rep.Err, human(rep))
	}

	delete(s.api.fail, "rest/firewallgroup")
	s.world.Live["unifi_firewall_group.lab"] = s.world.State["unifi_firewall_group.lab"]
	s.api.records["rest/firewallgroup"] = append(s.api.records["rest/firewallgroup"], object{"_id": "g1", "name": "lab"})
	if rep := run(t, s.options()); rep.Err != nil || rep.Exit(false) != 3 || s.read("old.tf") != old.String() {
		t.Errorf("five deletions passed the limit: %v\n%s", rep.Err, human(rep))
	}
	opts := s.options()
	opts.AllowDelete = []string{"unifi_wlan.attic"}
	for _, name := range []string{"a", "b", "c", "d"} {
		opts.AllowDelete = append(opts.AllowDelete, "unifi_firewall_group."+name)
	}
	rep = run(t, opts)
	if rep.Err != nil || rep.Exit(false) != 0 || s.read("main.tf") != code || strings.Contains(s.read("old.tf"), "resource") {
		t.Errorf("%v\n%s\n%s", rep.Err, human(rep), s.read("old.tf"))
	}
	if strings.Contains(s.read("COVERAGE.md"), "answered 500") {
		t.Error("COVERAGE.md still names the type")
	}
}

type baseFile struct{ Entries []struct{ Address string } }

func (b baseFile) has(address string) bool {
	return slices.ContainsFunc(b.Entries, func(e struct{ Address string }) bool { return e.Address == address })
}

func TestOtherProvidersAreLeftAlone(t *testing.T) {
	const main = "resource \"random_pet\" \"a\" {\n  length = 2\n}\n"
	s := newSite(t, map[string]string{"main.tf": main})
	s.world.State["random_pet.a"] = object{"length": 2}
	s.world.Live["random_pet.a"] = object{"length": 3}
	rep := run(t, s.options())
	if rep.Err != nil || rep.Changed || s.read("main.tf") != main || strings.Contains(human(rep), "random_pet") {
		t.Errorf("%v\n%s", rep.Err, human(rep))
	}
}

// A hand-written MAC in capitals is still found in the listing, and a device
// under a new id is not deleted and added.
func TestNewIDIsNotADeletion(t *testing.T) {
	s := newSite(t, map[string]string{"main.tf": groups})
	s.has("unifi_firewall_group.lab", object{"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}})
	s.has("unifi_firewall_group.dmz", object{"id": "g2", "name": "dmz"})
	s.gone("unifi_firewall_group.lab")
	s.api.records["rest/firewallgroup"] = append(s.api.records["rest/firewallgroup"], object{"_id": "g9", "name": "lab"})
	rep := run(t, s.options())
	if rep.Err != nil || s.read("main.tf") != groups || !strings.Contains(human(rep), "new id") {
		t.Errorf("%v\n%s", rep.Err, human(rep))
	}
}

func TestPendingImportAndCreate(t *testing.T) {
	main := groups + "\nimport {\n  to = unifi_firewall_group.lab\n  id = \"g1\"\n}\n"
	s := newSite(t, map[string]string{"main.tf": main})
	s.world.Live["unifi_firewall_group.lab"] = object{"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}}
	s.api.records["rest/firewallgroup"] = []object{{"_id": "g1", "name": "lab"}}
	rep := run(t, s.options())
	text := human(rep)
	if rep.Err != nil || s.read("main.tf") != main || strings.Contains(text, `with id "g1"`) {
		t.Errorf("%v\n%s", rep.Err, text)
	}
}

func failures() map[string]func(*site, *Options) {
	nth := func(n int, then func() error) func() error {
		return func() error {
			if n--; n == 0 {
				return then()
			}
			return nil
		}
	}
	return map[string]func(*site, *Options){
		"connection lost":  func(s *site, _ *Options) { s.api.fail["rest/wlanconf"] = errors.New("connection refused") },
		"networks fail":    func(s *site, _ *Options) { s.api.fail["rest/networkconf"] = errServer },
		"login refused":    func(s *site, _ *Options) { s.api.fail["rest/networkconf"] = errors.New("login refused") },
		"managed type 404": func(s *site, _ *Options) { s.api.fail["rest/firewallgroup"] = errNotFound },
		"schema fails":     func(s *site, o *Options) { s.world.Fail = "providers"; o.TofuEnv = s.options().TofuEnv },
		"plan fails":       func(s *site, o *Options) { s.world.Fail = "plan"; o.TofuEnv = s.options().TofuEnv },
		"show fails":       func(s *site, o *Options) { s.world.Fail = "show"; o.TofuEnv = s.options().TofuEnv },
		"bad module":       func(s *site, _ *Options) { s.put("bad.tf", "resource {") },
		"bad base file":    func(s *site, _ *Options) { s.put("ubitofu.base.json", "{") },
		"new file does not parse": func(_ *site, o *Options) {
			o.built = func(data map[string][]byte) { data["main.tf"] = []byte("resource {") }
		},
		"file changed": func(s *site, o *Options) {
			o.beforeWrite = func(map[string][]byte) { s.put("main.tf", "# edited meanwhile\n") }
		},
		"file added": func(s *site, o *Options) {
			o.beforeWrite = func(map[string][]byte) { s.put("more.tf", "# new\n") }
		},
		"file removed": func(s *site, o *Options) {
			o.beforeWrite = func(map[string][]byte) { _ = os.Remove(filepath.Join(s.dir, "old.tf")) }
		},
		"base file changed": func(s *site, o *Options) {
			o.beforeWrite = func(map[string][]byte) { s.put("ubitofu.base.json", `{"version":1,"entries":[]}`) }
		},
		"coverage file appeared": func(s *site, o *Options) {
			o.beforeWrite = func(map[string][]byte) { s.put("COVERAGE.md", "mine") }
		},
		"write fails": func(_ *site, o *Options) {
			fail := nth(3, func() error { return errors.New("disk full") })
			o.writeFile = func(target string, data []byte, mode fs.FileMode) (string, error) {
				if err := fail(); err != nil {
					return "", err
				}
				return writeTemp(target, data, mode)
			}
		},
		"first rename fails": func(_ *site, o *Options) {
			o.rename = func(string, string) error { return errors.New("read-only") }
		},
		// Not a refusal: tofu did not get as far as planning.
		"import plan breaks": func(s *site, o *Options) { s.world.Fail = "import"; o.TofuEnv = s.options().TofuEnv },
	}
}

func TestFailuresLeaveTheModuleAlone(t *testing.T) {
	for name, inject := range failures() {
		t.Run(name, func(t *testing.T) {
			s := lab(t)
			opts := s.options()
			var want map[string]string
			inject(s, &opts)
			// What the test itself does to the directory during the run is kept.
			if hook := opts.beforeWrite; hook != nil {
				opts.beforeWrite = func(data map[string][]byte) { hook(data); want = s.snapshot() }
			} else {
				want = s.snapshot()
			}
			rep := run(t, opts)
			if rep.Err == nil || rep.Exit(false) != 1 {
				t.Fatalf("no error:\n%s", human(rep))
			}
			if rep.Changed || rep.CoverageChanged || len(rep.ChangedPaths) != 0 {
				t.Errorf("report claims changes: %v", rep.ChangedPaths)
			}
			if got := s.snapshot(); !maps.Equal(got, want) {
				t.Errorf("%v left the module as %q, want %q", rep.Err, got, want)
			}
		})
	}
}

func TestAnotherRunHoldsTheLock(t *testing.T) {
	s := lab(t)
	opts := s.options()
	held, err := tofu.Open(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	s.put(".ubitofu-tmp-theirs", "in use")
	before := s.snapshot()
	rep := Reconcile(t.Context(), opts)
	if rep.Err == nil || !strings.Contains(rep.Err.Error(), "another ubitofu is running in "+s.dir) {
		t.Fatal(rep.Err)
	}
	if !maps.Equal(s.snapshot(), before) {
		t.Error("changed the module")
	}
}

func TestMissingWorkdirIsNotCreated(t *testing.T) {
	opts := lab(t).options()
	opts.Config.Workdir = filepath.Join(t.TempDir(), "typo")
	if rep := Reconcile(t.Context(), opts); rep.Err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Stat(opts.Config.Workdir); !errors.Is(err, fs.ErrNotExist) {
		t.Error(err)
	}
}

func TestRenameFailsMidway(t *testing.T) {
	s := lab(t)
	before := s.snapshot()
	opts := s.options()
	done := 0
	opts.rename = func(from, to string) error {
		if done == 1 {
			return errors.New("read-only")
		}
		done++
		return os.Rename(from, to)
	}
	rep := run(t, opts)
	want := "read-only\nwritten: main.tf\nnot written: reconciled_new.tf, old.tf, COVERAGE.md, ubitofu.base.json"
	if rep.Err == nil || rep.Err.Error() != want {
		t.Fatalf("err = %v", rep.Err)
	}
	if !slices.Equal(rep.ChangedPaths, []string{"main.tf"}) || !rep.Changed || rep.CoverageChanged {
		t.Errorf("changed %v", rep.ChangedPaths)
	}
	after := s.snapshot()
	if len(after) != len(before) || after["old.tf"] != before["old.tf"] || after["main.tf"] == before["main.tf"] {
		t.Errorf("left %q", after)
	}
	// The next run finishes the rest.
	if rep := run(t, s.options()); rep.Err != nil || s.read("old.tf") != "" || s.read("ubitofu.base.json") == "" {
		t.Errorf("%v\n%s", rep.Err, human(rep))
	}
}

// Set, a test binary runs reconcile on that directory and dies after the first
// rename, as if killed.
const (
	killEnv      = "UBITOFU_TEST_KILL"
	killWorldEnv = "UBITOFU_TEST_KILL_WORLD"
)

func killedRun(dir string) {
	exe, _ := os.Executable()
	s := &api{records: map[string][]object{}}
	_ = os.Unsetenv(killEnv)
	opts := Options{
		Controller: s, TofuBinary: exe, TofuEnv: append(os.Environ(), worldEnv+"="+os.Getenv(killWorldEnv)),
		NotFound: func(error) bool { return false },
		rename: func(from, to string) error {
			if err := os.Rename(from, to); err != nil {
				return err
			}
			os.Exit(7)
			return nil
		},
	}
	opts.Config.Workdir, opts.Config.Site = dir, "default"
	rep := Reconcile(context.Background(), opts)
	fmt.Println(rep.Err, human(rep))
	os.Exit(1)
}

func TestKilledBetweenRenames(t *testing.T) {
	s := newSite(t, map[string]string{"a.tf": groups, "z.tf": devices})
	s.has("unifi_firewall_group.lab", object{"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}})
	s.has("unifi_firewall_group.dmz", object{"id": "g2", "name": "dmz"})
	s.has("unifi_device.sw", object{
		"id": "d1", "mac": "AA:BB:CC:00:00:01", "uptime": 1, "port_override": []any{port(1, "uplink"), port(2, "printer")},
	})
	s.ui("unifi_firewall_group.lab", "name", "lab2")
	s.ui("unifi_device.sw", "port_override", []any{port(1, "uplink"), port(2, "scanner")})
	s.options() // writes the world
	cmd := exec.CommandContext(t.Context(), os.Args[0])
	cmd.Env = append(os.Environ(), killEnv+"="+s.dir, killWorldEnv+"="+s.worldTo)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("%v\n%s", err, out)
	}
	unlocked(t, s.dir)
	left, _ := filepath.Glob(filepath.Join(s.dir, tempPrefix+"*"))
	if len(left) == 0 || !strings.Contains(s.read("a.tf"), "lab2") || s.read("z.tf") != devices {
		t.Fatalf("not killed midway: %v %q", left, s.snapshot())
	}
	if rep := run(t, s.options()); rep.Err != nil || !strings.Contains(s.read("z.tf"), "scanner") {
		t.Fatalf("%v\n%s", rep.Err, human(rep))
	}
	if left, _ := filepath.Glob(filepath.Join(s.dir, tempPrefix+"*")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

func TestCancellation(t *testing.T) {
	for name, at := range map[string]func(*site, *Options, context.CancelFunc){
		"before": func(_ *site, _ *Options, cancel context.CancelFunc) { cancel() },
		"listing": func(s *site, _ *Options, cancel context.CancelFunc) {
			s.api.on = func(string) { cancel() }
		},
		"planning": func(s *site, o *Options, cancel context.CancelFunc) {
			s.world.Fail = "hang"
			o.TofuEnv = s.options().TofuEnv
			go func() {
				for {
					if _, err := os.Stat(s.worldTo + ".planning"); err == nil {
						cancel()
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
		},
		"built, in a dry run": func(_ *site, o *Options, cancel context.CancelFunc) {
			o.DryRun = true
			o.built = func(map[string][]byte) { cancel() }
		},
		// The last temporary file is written, and nothing renamed yet.
		"writing": func(_ *site, o *Options, cancel context.CancelFunc) {
			o.writeFile = func(target string, data []byte, mode fs.FileMode) (string, error) {
				if filepath.Base(target) == "ubitofu.base.json" {
					cancel()
				}
				return writeTemp(target, data, mode)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := lab(t)
			opts := s.options()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			at(s, &opts, cancel)
			before := s.snapshot()
			rep := Reconcile(ctx, opts)
			if !errors.Is(rep.Err, context.Canceled) {
				t.Errorf("err = %v", rep.Err)
			}
			if got := s.snapshot(); !maps.Equal(got, before) {
				t.Errorf("left %q", got)
			}
			unlocked(t, s.dir)
		})
	}
	// Once renaming starts, the run finishes.
	s := lab(t)
	opts := s.options()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts.rename = func(from, to string) error {
		cancel()
		return os.Rename(from, to)
	}
	if rep := Reconcile(ctx, opts); rep.Err != nil || s.read("old.tf") != "" || s.read("ubitofu.base.json") == "" {
		t.Errorf("%v", rep.Err)
	}
}

func TestCoverageFailuresDoNotStopTheRun(t *testing.T) {
	s := lab(t)
	s.api.fail["rest/channelplan"] = errors.New("500 canary-api-key")
	s.api.fail["rest/dpiapp"] = errNotFound
	rep := run(t, s.options())
	if rep.Err != nil || !strings.Contains(s.read("COVERAGE.md"), "rest/channelplan") {
		t.Fatalf("%v", rep.Err)
	}
	if len(s.warnings) != 1 || !strings.Contains(s.warnings[0], "500 [redacted]") {
		t.Errorf("warnings %q", s.warnings)
	}
}

// The fields checked are those of the provider the module has installed.
func TestCoverageUsesTheProviderSchema(t *testing.T) {
	s := lab(t)
	s.api.records["rest/firewallgroup"][0]["new_flag"] = true
	rep := run(t, s.options())
	md := s.read("COVERAGE.md")
	if rep.Err != nil || !strings.Contains(md, "field unifi_firewall_group new_flag: the provider does not map it") ||
		strings.Contains(md, "field unifi_firewall_group name") || strings.Contains(md, "unifi_firewall_group: no map") {
		t.Errorf("%v\n%s", rep.Err, md)
	}
}

func TestSomeoneElsesCoverageFileStays(t *testing.T) {
	s := lab(t)
	s.put("COVERAGE.md", "our notes\n")
	rep := run(t, s.options())
	if rep.Err != nil || s.read("COVERAGE.md") != "our notes\n" || rep.CoverageChanged {
		t.Fatalf("%v %q", rep.Err, s.read("COVERAGE.md"))
	}
	if !strings.Contains(human(rep), "not checked: file COVERAGE.md") {
		t.Errorf("%s", human(rep))
	}
}

func TestLinksAndModesSurvive(t *testing.T) {
	s := lab(t)
	shared := filepath.Join(t.TempDir(), "main.tf")
	if err := os.Rename(filepath.Join(s.dir, "main.tf"), shared); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared, filepath.Join(s.dir, "main.tf")); err != nil {
		t.Fatal(err)
	}
	if rep := run(t, s.options()); rep.Err != nil {
		t.Fatal(rep.Err)
	}
	link, err := os.Lstat(filepath.Join(s.dir, "main.tf"))
	if err != nil || link.Mode()&fs.ModeSymlink == 0 {
		t.Fatal("link replaced", err)
	}
	info, err := os.Stat(shared)
	if err != nil || info.Mode().Perm() != 0o600 || !strings.Contains(s.read("main.tf"), "lab2") {
		t.Errorf("%v %v", err, info.Mode())
	}
}

func TestWriteOrder(t *testing.T) {
	s := lab(t)
	s.put("imports.tf", "import {\n  to = unifi_firewall_group.old\n  id = \"g3\"\n}\n")
	s.put("old.tf", "resource \"unifi_firewall_group\" \"old\" {\n  name = \"old\"\n}\n")
	s.put("a.tf", "# nothing\n")
	var order []string
	opts := s.options()
	opts.rename = func(from, to string) error {
		order = append(order, filepath.Base(to))
		return os.Rename(from, to)
	}
	if rep := run(t, opts); rep.Err != nil {
		t.Fatal(rep.Err)
	}
	want := []string{"imports.tf", "main.tf", "reconciled_new.tf", "old.tf", "COVERAGE.md", "ubitofu.base.json"}
	if !slices.Equal(order, want) {
		t.Errorf("order %v", order)
	}
}

func TestNewObjects(t *testing.T) {
	s := lab(t)
	s.api.records["rest/wlanconf"] = []object{
		{"_id": "w7", "name": "iot"}, {"_id": "w8", "name": "broken"}, {"_id": "w9", "name": "guests"},
	}
	s.world.Reads["w7"] = object{"id": "w7", "name": "iot", "passphrase": "iot-secret"}
	s.world.Refuse = []string{"w8"}
	s.world.Variables = map[string]struct {
		Value     any
		Sensitive bool
	}{"wlan_iot_psk": {"iot-secret", true}}
	rep := run(t, s.options())
	text := human(rep)
	if rep.Err != nil || rep.Exit(false) != 3 {
		t.Fatalf("%v\n%s", rep.Err, text)
	}
	added := s.read("reconciled_new.tf")
	for _, want := range []string{
		`to = unifi_wlan.iot`, `to = unifi_wlan.guests`, "passphrase = var.wlan_iot_psk", "hide_ssid = true",
	} {
		if !strings.Contains(added, want) {
			t.Errorf("reconciled_new.tf lacks %q:\n%s\n%s", want, added, text)
		}
	}
	if strings.Contains(added, "w8") || !strings.Contains(s.read("unifi-variables.tf"), `"wlan_iot_psk"`) {
		t.Errorf("%s\n%s", added, s.read("unifi-variables.tf"))
	}
	for _, want := range []string{"cannot import w8", "TF_VAR_wlan_iot_psk", "did not return this secret"} {
		if !strings.Contains(text, want) {
			t.Errorf("report lacks %q:\n%s", want, text)
		}
	}
	if !strings.Contains(s.read("ubitofu.base.json"), "unifi_wlan.guests") {
		t.Errorf("base lacks the new objects:\n%s", s.read("ubitofu.base.json"))
	}

	// Before the import is applied: nothing to add again, and a UI edit is a UI edit.
	before := s.snapshot()
	s.api.records["rest/wlanconf"] = slices.Delete(s.api.records["rest/wlanconf"], 1, 2)
	if rep := run(t, s.options()); rep.Err != nil || rep.Changed || !maps.Equal(s.snapshot(), before) {
		t.Fatalf("%v %v\n%s", rep.Err, rep.ChangedPaths, human(rep))
	}
	s.world.Reads["w9"] = object{"id": "w9", "name": "visitors", "hide_ssid": true}
	rep = run(t, s.options())
	if rep.Err != nil || !strings.Contains(s.read("reconciled_new.tf"), `name      = "visitors"`) {
		t.Fatalf("%v\n%s\n%s", rep.Err, human(rep), s.read("reconciled_new.tf"))
	}
}

// Declared, imported or only in the state, an object with the name of a
// temporary import would be read in place of the new one.
func TestTemporaryImportNamesAreUnused(t *testing.T) {
	const mine = "resource \"unifi_firewall_group\" \"ubitofu_new_0\" {\n  name = \"mine\"\n}\n"
	s := newSite(t, map[string]string{"main.tf": mine})
	s.has("unifi_firewall_group.ubitofu_new_0", object{"id": "g1", "name": "mine"})
	s.has("unifi_firewall_group.ubitofu_new_1", object{"id": "g2", "name": "removed"})
	s.api.records["rest/firewallgroup"] = append(s.api.records["rest/firewallgroup"], object{"_id": "g3", "name": "new"})
	s.world.Reads = map[string]object{"g3": {"id": "g3", "name": "new"}}
	rep := run(t, s.options())
	added, ok := strings.CutPrefix(s.read("main.tf"), mine)
	if rep.Err != nil || !ok || !strings.Contains(added, `"g3"`) || !strings.Contains(added, `= "new"`) {
		t.Errorf("%v\n%s\n%s", rep.Err, human(rep), s.read("main.tf"))
	}
}

func TestANewObjectReadFromElsewhereIsRefused(t *testing.T) {
	for name, read := range map[string]object{
		"another id":   {"id": "g2", "name": "elsewhere"},
		"no id":        {"name": "elsewhere"},
		"another site": {"id": "g1", "name": "elsewhere", "site": "branch"},
	} {
		s := newSite(t, nil)
		s.api.records["rest/firewallgroup"] = []object{{"_id": "g1", "name": "lab"}}
		s.world.Reads = map[string]object{"g1": read}
		rep := run(t, s.options())
		if text := human(rep); rep.Err != nil || s.read("reconciled_new.tf") != "" || !strings.Contains(text, "the provider read another object") {
			t.Errorf("%s: %v\n%s", name, rep.Err, text)
		}
	}
}

func TestADeviceIsLookedUpBeforeItIsDeleted(t *testing.T) {
	for name, tt := range map[string]struct {
		answer  []object
		err     error
		deleted bool
	}{
		"the list was cut short":     {answer: []object{{"mac": "aa:bb:cc:00:00:02", "adopted": true}}},
		"no answer":                  {err: errServer},
		"another device":             {answer: []object{{"mac": "aa:bb:cc:00:00:03", "adopted": false}}},
		"nothing about adoption":     {answer: []object{{"mac": "aa:bb:cc:00:00:02"}}},
		"no mac":                     {answer: []object{{"adopted": false}}},
		"unknown to UniFi":           {err: errors.New("api.err.UnknownDevice (400)"), deleted: true},
		"not found":                  {err: errNotFound, deleted: true},
		"an empty answer":            {answer: []object{}, deleted: true},
		"forgotten and waiting only": {answer: []object{{"mac": "aa:bb:cc:00:00:02", "adopted": false}}, deleted: true},
	} {
		s := newSite(t, map[string]string{"main.tf": "resource \"unifi_device\" \"a\" {\n  mac = \"aa:bb:cc:00:00:01\"\n}\n" +
			"resource \"unifi_device\" \"b\" {\n  mac = \"AA:BB:CC:00:00:02\"\n}\n"})
		s.has("unifi_device.a", object{"id": "d1", "mac": "aa:bb:cc:00:00:01"})
		s.has("unifi_device.b", object{"id": "d2", "mac": "AA:BB:CC:00:00:02"})
		s.gone("unifi_device.b")
		s.api.records["stat/device/aa:bb:cc:00:00:02"], s.api.fail["stat/device/aa:bb:cc:00:00:02"] = tt.answer, tt.err
		rep := run(t, s.options())
		if deleted := !strings.Contains(s.read("main.tf"), `"b"`); deleted != tt.deleted || rep.Err != nil {
			t.Errorf("%s: deleted %t\n%s", name, deleted, human(rep))
		}
	}
}

func TestNoReferenceToADeletedObject(t *testing.T) {
	const id = "0123456789abcdef01234567"
	for name, deleted := range map[string]bool{"kept": false, "deleted": true} {
		t.Run(name, func(t *testing.T) {
			s := lab(t)
			s.has("unifi_firewall_group.old", object{"id": id, "name": "old"})
			if deleted {
				s.gone("unifi_firewall_group.old")
			}
			s.world.Reads["w9"]["network_id"] = id
			rep := run(t, s.options())
			added := s.read("reconciled_new.tf")
			if rep.Err != nil || (s.read("old.tf") == "") != deleted {
				t.Fatalf("%v\n%s", rep.Err, human(rep))
			}
			want := "unifi_firewall_group.old.id"
			if deleted {
				want = `"` + id + `"`
			}
			if !strings.Contains(added, want) {
				t.Errorf("want network_id = %s:\n%s", want, added)
			}
		})
	}
}

func TestImportFileNeverStays(t *testing.T) {
	const marked = "# ubitofu: temporary, removed when the run ends\nimport {\n  to = unifi_wlan.x\n  id = \"w9\"\n}\n"
	none := func(t *testing.T, s *site) {
		t.Helper()
		for name := range s.snapshot() {
			if name == "ubitofu-imports.tf" || strings.HasPrefix(name, tempPrefix) {
				t.Error("left", name)
			}
		}
	}
	t.Run("finished", func(t *testing.T) {
		s := lab(t)
		opts := s.options()
		opts.DryRun = true
		if rep := run(t, opts); rep.Err != nil || !slices.Contains(rep.ChangedPaths, "reconciled_new.tf") {
			t.Fatal(rep.Err, rep.ChangedPaths)
		}
		none(t, s)
	})
	for _, fail := range []string{"import", "hang-import"} {
		t.Run(fail, func(t *testing.T) {
			s := lab(t)
			s.world.Fail = fail
			opts := s.options()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if fail == "hang-import" {
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(s.worldTo + ".planning"); err == nil {
							cancel()
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			before := s.snapshot()
			rep := Reconcile(ctx, opts)
			if rep.Err == nil || fail == "hang-import" && !errors.Is(rep.Err, context.Canceled) {
				t.Errorf("err = %v", rep.Err)
			}
			none(t, s)
			if !maps.Equal(s.snapshot(), before) {
				t.Error("the module changed")
			}
			unlocked(t, s.dir)
		})
	}
	t.Run("somebody else's", func(t *testing.T) {
		s := lab(t)
		s.put("ubitofu-imports.tf", "# mine\n")
		before := s.snapshot()
		rep := Reconcile(t.Context(), s.options())
		if rep.Err == nil || !strings.Contains(rep.Err.Error(), "did not write this one") || !maps.Equal(s.snapshot(), before) {
			t.Error(rep.Err)
		}
	})
	t.Run("left by a killed run", func(t *testing.T) {
		s := lab(t)
		s.put("ubitofu-imports.tf", marked)
		if rep := run(t, s.options()); rep.Err != nil {
			t.Fatal(rep.Err)
		}
		none(t, s)
	})
}

func TestNoSecretGetsOut(t *testing.T) {
	const canary = "canary-passphrase"
	s := newSite(t, map[string]string{"main.tf": `variable "psk" {
  sensitive = true
}

resource "unifi_wlan" "home" {
  name       = "home"
  passphrase = var.psk
}

resource "unifi_wlan" "office" {
  name = "office"
}
`})
	s.world.Variables = map[string]struct {
		Value     any
		Sensitive bool
	}{"psk": {canary + "-var", true}, "wlan_new_psk": {canary + "-read", true}}
	s.has("unifi_wlan.home", object{"id": "w1", "name": "home", "passphrase": canary + "-var"})
	s.has("unifi_wlan.office", object{"id": "w2", "name": "office", "passphrase": nil})
	s.ui("unifi_wlan.home", "passphrase", canary+"-ui")
	s.ui("unifi_wlan.home", "name", "house")
	s.ui("unifi_wlan.office", "passphrase", canary+"-office")
	s.ui("unifi_wlan.office", "name", "study")
	s.api.records["rest/wlanconf"][0]["x_passphrase"] = canary + "-raw"
	s.api.records["rest/wlanconf"] = append(s.api.records["rest/wlanconf"], object{
		"_id": "w3", "name": "new", "x_passphrase": canary + "-new",
	})
	s.world.Reads = map[string]object{"w3": {"id": "w3", "name": "new", "passphrase": canary + "-read"}}
	var said []string
	check := func(rep report.Report) {
		t.Helper()
		data, err := rep.JSON()
		if err != nil {
			t.Fatal(err)
		}
		said = append(said, human(rep), string(data), fmt.Sprint(rep.Err), fmt.Sprintf("%+v", rep))
	}
	rep := run(t, s.options())
	if rep.Err != nil || rep.Exit(false) != 3 {
		t.Fatalf("%v\n%s", rep.Err, human(rep))
	}
	// The new object's secret went through rendering.
	if !strings.Contains(s.read("main.tf"), "var.wlan_new_psk") {
		t.Errorf("%s", s.read("main.tf"))
	}
	check(rep)
	s.api.fail["rest/wlanconf"] = errors.New("refused for canary-api-key")
	check(run(t, s.options()))
	delete(s.api.fail, "rest/wlanconf")
	s.world.Fail = "show"
	check(run(t, s.options()))
	for name, text := range s.snapshot() {
		said = append(said, name+": "+text)
	}
	said = append(said, s.warnings...)
	for _, text := range said {
		if strings.Contains(text, "canary-") {
			t.Errorf("a secret got out:\n%s", text)
		}
	}
}

// A setting only the code can unset is captured when UniFi sets it, or the next
// apply would undo the change.
func TestSettingTheCodeLeavesOut(t *testing.T) {
	s := newSite(t, map[string]string{"main.tf": groups})
	s.has("unifi_firewall_group.lab", object{"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}, "note": nil})
	s.has("unifi_firewall_group.dmz", object{"id": "g2", "name": "dmz"})
	s.ui("unifi_firewall_group.lab", "note", "rack 3")
	if rep := run(t, s.options()); rep.Err != nil || !strings.Contains(s.read("main.tf"), `note    = "rack 3"`) {
		t.Errorf("%v\n%s\n%s", rep.Err, human(rep), s.read("main.tf"))
	}
}

func TestRefusedDeletionLeavesTheOtherEdits(t *testing.T) {
	main := groups + "\nresource \"unifi_wlan\" \"w\" {\n  name       = \"w\"\n  network_id = unifi_firewall_group.lab.id\n}\n"
	s := newSite(t, map[string]string{"main.tf": main})
	s.has("unifi_firewall_group.lab", object{"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}})
	s.has("unifi_firewall_group.dmz", object{"id": "g2", "name": "dmz"})
	s.has("unifi_wlan.w", object{"id": "w1", "name": "w", "network_id": "g1"})
	s.gone("unifi_firewall_group.lab")
	s.ui("unifi_wlan.w", "name", "w2")
	rep := run(t, s.options())
	got := s.read("main.tf")
	if rep.Err != nil || rep.Exit(false) != 3 || !strings.Contains(got, `"unifi_firewall_group" "lab"`) ||
		!strings.Contains(got, `"w2"`) || !strings.Contains(human(rep), "is still used at main.tf:") {
		t.Errorf("%v\n%s\n%s", rep.Err, human(rep), got)
	}
}

// Entries of resources the module no longer has would never be applied.
func TestStaleBaseEntriesGo(t *testing.T) {
	s := newSite(t, map[string]string{"main.tf": groups, "ubitofu.base.json": `{"version":1,"entries":[
{"address":"unifi_firewall_group.removed","path":"name","was":null,"captured":"x"}]}`})
	s.has("unifi_firewall_group.lab", object{"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}})
	s.has("unifi_firewall_group.dmz", object{"id": "g2", "name": "dmz"})
	rep := run(t, s.options())
	if rep.Err != nil || rep.Changed || strings.Contains(s.read("ubitofu.base.json"), "removed") {
		t.Errorf("%v\n%s", rep.Err, s.read("ubitofu.base.json"))
	}
}

func TestDeviceIsNeverCreated(t *testing.T) {
	s := newSite(t, map[string]string{"main.tf": "resource \"unifi_device\" \"sw\" {\n  mac = \"aa:bb:cc:00:00:01\"\n}\n"})
	rep := run(t, s.options())
	if rep.Err != nil || !strings.Contains(human(rep), "cannot be created") {
		t.Errorf("%v\n%s", rep.Err, human(rep))
	}
}

// Statistics move on every read. Only the setting a person changed appears.
func TestDeviceStatisticsAreNotChanges(t *testing.T) {
	const main = "resource \"unifi_device\" \"sw\" {\n  mac = \"aa:bb:cc:00:00:01\"\n\n" +
		"  port_override {\n    index = 1\n    name  = \"uplink\"\n  }\n}\n"
	s := newSite(t, map[string]string{"main.tf": main})
	stats := func(uptime int, state string) object {
		return object{
			"id": "d1", "mac": "aa:bb:cc:00:00:01", "name": "switch", "uptime": uptime, "stats": object{"rx": uptime},
			"port_override": []any{object{"index": 1, "name": "uplink", "poe_mode": "auto", "state": state}},
		}
	}
	s.has("unifi_device.sw", stats(1, "up"))
	now := stats(2, "down")
	now["port_override"] = []any{object{"index": 1, "name": "trunk", "poe_mode": "auto", "state": "down"}}
	now["name"] = "renamed" // optional and computed, and left out of the code
	s.world.Live["unifi_device.sw"] = now
	for n, uptime := range []int{2, 3} {
		s.world.Live["unifi_device.sw"]["uptime"] = uptime
		rep := run(t, s.options())
		text := human(rep)
		if rep.Err != nil || rep.Exit(false) != 0 || !strings.Contains(s.read("main.tf"), `"trunk"`) {
			t.Fatalf("%v\n%s", rep.Err, text)
		}
		for _, unwanted := range []string{"uptime", "stats", "state"} {
			if strings.Contains(text, unwanted) || strings.Contains(s.read("ubitofu.base.json"), unwanted) {
				t.Errorf("run %d mentions %s:\n%s\n%s", n+1, unwanted, text, s.read("ubitofu.base.json"))
			}
		}
		// What a person changed is still there.
		if !strings.Contains(text, `Was: "switch". UniFi has: "renamed"`) || n == 0 && !strings.Contains(text, "port_override[index=1].name") {
			t.Errorf("run %d lacks a real change:\n%s", n+1, text)
		}
	}
}

func TestEveryImportRefused(t *testing.T) {
	// A controller that fails during the import plan refuses nothing.
	t.Run("controller fails", func(t *testing.T) {
		s := lab(t)
		s.world.Fail = "dies-at-import"
		before := s.snapshot()
		rep := run(t, s.options())
		if rep.Err == nil || !strings.Contains(rep.Err.Error(), "the controller is gone") || len(rep.Refused) != 1 {
			t.Errorf("%v\n%s", rep.Err, human(rep))
		}
		if !maps.Equal(s.snapshot(), before) {
			t.Error("wrote the other edits")
		}
	})
	t.Run("the provider refuses them", func(t *testing.T) {
		s := lab(t)
		s.api.records["rest/wlanconf"] = []object{{"_id": "w8", "name": "a"}, {"_id": "w9", "name": "b"}}
		s.world.Refuse = []string{"w8", "w9"}
		rep := run(t, s.options())
		text := human(rep)
		if rep.Err != nil || !strings.Contains(text, "cannot import w8") || !strings.Contains(text, "cannot import w9") ||
			!strings.Contains(s.read("main.tf"), "lab2") {
			t.Errorf("%v\n%s", rep.Err, text)
		}
		ran, err := os.ReadFile(s.worldTo + ".plans")
		if err != nil || !strings.HasSuffix(string(ran), "import\nplan\n") {
			t.Errorf("the plain plan was not run again: %v %q", err, ran)
		}
	})
}

type stubRunner struct {
	schema tofu.Schema
	plan   tofu.Plan
	closed bool
}

func (r *stubRunner) Schema(context.Context) (tofu.Schema, error) { return r.schema, nil }

func (r *stubRunner) Plan(context.Context, tofu.Schema) (tofu.Plan, error) {
	return r.plan, nil
}

func (r *stubRunner) Saved(context.Context, tofu.Schema, string) (tofu.Plan, error) {
	return tofu.Plan{}, nil
}

func (r *stubRunner) ReadImports(context.Context, tofu.Schema, []tofu.Import) (map[string]tofu.Read, error) {
	return nil, nil
}

func (r *stubRunner) Close() error { r.closed = true; return nil }

func TestPluggableRunner(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte("resource \"unifi_firewall_group\" \"lab\" {\n  name = \"lab\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	str := func(s string) value.Value { return value.FromCty(cty.StringVal(s)) }
	stub := &stubRunner{
		schema: tofu.Schema{"unifi_firewall_group": {
			Attributes: map[string]*tfjson.SchemaAttribute{
				"id":   {AttributeType: cty.String, Computed: true},
				"name": {AttributeType: cty.String, Required: true},
			},
		}},
		plan: tofu.Plan{Changes: []tofu.Change{{
			Address: "unifi_firewall_group.lab",
			Type:    "unifi_firewall_group",
			Base:    value.Object(map[string]value.Value{"id": str("g1"), "name": str("lab")}),
			Desired: value.Object(map[string]value.Value{"id": str("g1"), "name": str("lab")}),
			Live:    value.Object(map[string]value.Value{"id": str("g1"), "name": str("bench")}),
		}}},
	}
	ctl := &api{records: map[string][]object{"rest/firewallgroup": {{"_id": "g1", "name": "bench"}}}}
	var gotDir, gotBin string
	rep := Reconcile(context.Background(), Options{
		Config:     config.Config{Workdir: dir, Site: "default"},
		Controller: ctl,
		TofuBinary: "/opt/bin/terraform",
		OpenRunner: func(d, binary string) (Runner, error) {
			gotDir, gotBin = d, binary
			return stub, nil
		},
	})
	if rep.Err != nil || rep.Exit(false) != 0 {
		t.Fatalf("err=%v exit=%d\n%s", rep.Err, rep.Exit(false), human(rep))
	}
	if gotDir != dir || gotBin != "/opt/bin/terraform" || !stub.closed {
		t.Errorf("open=(%q, %q) closed=%v", gotDir, gotBin, stub.closed)
	}
	got, err := os.ReadFile(filepath.Join(dir, "main.tf"))
	if err != nil || !strings.Contains(string(got), `"bench"`) {
		t.Errorf("main.tf = %q, %v", got, err)
	}
}
