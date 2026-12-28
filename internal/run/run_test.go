// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"context"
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

	"oddparts.dev/ubitofu/internal/edit"
	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/report"
	"oddparts.dev/ubitofu/internal/tofu"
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
	want := []string{"main.tf", "old.tf", "COVERAGE.md", "ubitofu.base.json"}
	if !slices.Equal(rep.ChangedPaths, want) || !rep.Changed || !rep.CoverageChanged {
		t.Errorf("changed %v %v %v", rep.ChangedPaths, rep.Changed, rep.CoverageChanged)
	}
	text := human(rep)
	for _, want := range []string{
		"unifi_device.sw", "computed by an expression", "main.tf:", "another item that needs you", `with id "w9"`,
		"New in UniFi.", "Deleted in UniFi. Removed from the code.",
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
	real := run(t, opts)
	if dry.Err != nil || real.Err != nil {
		t.Fatal(dry.Err, real.Err)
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
	b, err := real.JSON()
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
	run(t, s.options())
	if got := s.read("ubitofu.base.json"); strings.Contains(got, "fourth") {
		t.Errorf("base kept an applied entry:\n%s", got)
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
	opts.AllowDelete = []string{"unifi_firewall_group.old"}
	if rep = run(t, opts); rep.Err != nil || s.read("old.tf") != "" {
		t.Fatalf("%v\n%s", rep.Err, human(rep))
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
	s := newSite(t, map[string]string{"main.tf": groups})
	s.world.Live["unifi_firewall_group.lab"] = object{"id": "g1", "name": "lab", "members": []any{"10.0.0.1"}}
	s.world.Importing = []string{"unifi_firewall_group.lab"}
	s.api.records["rest/firewallgroup"] = []object{{"_id": "g1", "name": "lab"}}
	rep := run(t, s.options())
	text := human(rep)
	if rep.Err != nil || s.read("main.tf") != groups || strings.Contains(text, `with id "g1"`) {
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
		"controller error": func(s *site, _ *Options) { s.api.fail["rest/wlanconf"] = errors.New("503 Service Unavailable") },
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
		"adopter fails": func(_ *site, o *Options) {
			o.Adopt = func(context.Context, Found) (Adoption, error) { return Adoption{}, errors.New("import plan failed") }
		},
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
	want := "read-only\nwritten: main.tf\nnot written: old.tf, COVERAGE.md, ubitofu.base.json"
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
	want := []string{"imports.tf", "main.tf", "old.tf", "COVERAGE.md", "ubitofu.base.json"}
	if !slices.Equal(order, want) {
		t.Errorf("order %v", order)
	}
}

func TestAdopterSeam(t *testing.T) {
	s := lab(t)
	s.api.records["rest/wlanconf"] = []object{{"_id": "w8", "name": "iot"}, {"_id": "w9", "name": "guests"}}
	opts := s.options()
	opts.Adopt = func(_ context.Context, found Found) (Adoption, error) {
		var out Adoption
		for _, d := range found.New {
			if d.ImportID == "w8" {
				out.Refused = append(out.Refused, report.Refused{
					Type: d.Type, ImportID: d.ImportID, Reason: report.ImportRefused,
					Refusal: edit.Refusal{Why: "provider said no"},
				})
				continue
			}
			if no := found.Editor.Append("new.tf", []byte("resource \"unifi_wlan\" \"guests\" {\n  name = \"guests\"\n}\n")); no != nil {
				return out, no
			}
			d.Address = "unifi_wlan.guests"
			out.Decisions = append(out.Decisions, d)
			out.Records = []merge.Record{}
		}
		return out, nil
	}
	rep := run(t, opts)
	text := human(rep)
	if rep.Err != nil || !strings.Contains(s.read("new.tf"), `"guests"`) || !strings.Contains(text, "provider said no") ||
		!strings.Contains(text, "lab") || !strings.Contains(s.read("main.tf"), "lab2") {
		t.Errorf("%v\n%s", rep.Err, text)
	}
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
	}{"psk": {canary + "-var", true}}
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
