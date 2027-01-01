// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"oddparts.dev/unifi-emu/herder"
)

// switches starts n emulated switches and adopts them into the site.
func switches(t *testing.T, ui *UI, network, informURL string, n int) []string {
	t.Helper()
	devices := make([]herder.RequestDevice, n)
	for i := range devices {
		devices[i].Model = "USM8P"
	}
	run, err := herder.Start(herder.Options{
		Binary: os.Getenv("UNIFI_TEST_HERDER_BIN"), Network: network, InformURL: informURL, Devices: devices,
	})
	if err != nil {
		t.Fatalf("start the herder (UNIFI_TEST_HERDER_BIN): %v", err)
	}
	t.Cleanup(func() {
		if err := run.Stop(); err != nil {
			t.Errorf("herder: %v", err)
		}
		if t.Failed() {
			t.Logf("herder stderr:\n%s", run.Stderr())
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), herder.DefaultStartupBudget)
	defer cancel()
	ready, err := run.Ready(ctx)
	if err != nil {
		t.Fatalf("herder: %v", err)
	}
	var macs []string
	for _, d := range ready {
		macs = append(macs, strings.ToLower(d.MAC))
		adopt(t, ui, strings.ToLower(d.MAC))
	}
	return macs
}

// device is the stat/device record of mac, or nil.
func device(t *testing.T, ui *UI, mac string) object {
	t.Helper()
	for _, d := range ui.call(t, http.MethodGet, "stat/device", nil) {
		if got, _ := d["mac"].(string); strings.EqualFold(got, mac) {
			return d
		}
	}
	return nil
}

// adopt clicks Adopt until the controller takes it: a device seconds old is refused.
func adopt(t *testing.T, ui *UI, mac string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	var asked time.Time
	var last string
	for {
		d := device(t, ui, mac)
		if d != nil && d["adopted"] == true && d["state"] == float64(1) {
			return
		}
		if d != nil && d["adopted"] != true && time.Since(asked) > time.Minute {
			status, raw, err := ui.send(t.Context(), http.MethodPost, ui.path("cmd/devmgr"), object{"cmd": "adopt", "mac": mac})
			last = string(raw)
			if err == nil && isOK(status) {
				asked = time.Now()
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("device %s was never adopted and connected: %v; last adopt answer %s", mac, d["state"], last)
		}
		time.Sleep(3 * time.Second)
	}
}

// A switch's ports and name follow the UI, and a forgotten switch leaves the code.
func TestDevicePortOverrides(t *testing.T) {
	c := controllers.Private(t)
	mask(c.APIKey)
	ui := newUI(t, c)
	macs := switches(t, ui, c.Network, c.InformURL, 2)
	id := idOf(device(t, ui, macs[0]))
	ports := func(t *testing.T, names ...string) {
		t.Helper()
		overrides := []object{}
		for i, name := range names {
			overrides = append(overrides, object{"port_idx": i + 1, "name": name, "poe_mode": "auto"})
		}
		ui.call(t, http.MethodPut, "rest/device/"+id, object{"port_overrides": overrides})
		// stat/device lags a write.
		time.Sleep(10 * time.Second)
	}
	ports(t, "uplink")

	s := newSandbox(t, c)
	_, noise := s.Adopt("reconcile")
	at, other := s.Address("unifi_device", macs[0]), s.Address("unifi_device", macs[1])
	if at == "" || other == "" {
		t.Fatalf("reconcile did not take both switches:\n%s", scrub(s.code()))
	}
	s.Holds(at, `port_override`, says("name", "uplink"))

	check := func(name string, change func(t *testing.T), then func(r Result)) {
		step(t, s, name, func(t *testing.T) {
			change(t)
			then(s.Take("reconcile"))
			s.Clean("after capturing: "+name, noise)
		})
	}
	check("port edit", func(t *testing.T) { ports(t, "trunk") },
		func(Result) { s.Holds(at, says("name", "trunk")) })
	check("port added", func(t *testing.T) { ports(t, "trunk", "printer") },
		func(r Result) { s.Holds(at, says("name", "trunk"), says("name", "printer")) })
	check("port removed", func(t *testing.T) { ports(t, "trunk") },
		func(Result) {
			if strings.Contains(s.Block(at), "printer") {
				s.t.Errorf("the removed override is still there:\n%s", s.Block(at))
			}
		})
	check("device renamed", func(t *testing.T) {
		ui.call(t, http.MethodPut, "rest/device/"+id, object{"name": "rack-switch"})
		time.Sleep(10 * time.Second)
	}, func(Result) { s.Holds(at, says("name", "rack-switch")) })
	check("device forgotten", func(t *testing.T) {
		// A switch can briefly report DeviceBusy while provisioning finishes.
		deadline := time.Now().Add(30 * time.Second)
		for {
			status, raw, err := ui.send(t.Context(), http.MethodPost, ui.path("cmd/sitemgr"), object{"cmd": "delete-device", "mac": macs[1]})
			if err == nil && isOK(status) {
				return
			}
			if !strings.Contains(string(raw), "api.err.DeviceBusy") || time.Now().After(deadline) {
				t.Fatalf("POST cmd/sitemgr: HTTP %d: %.600s %v", status, scrub(string(raw)), err)
			}
			time.Sleep(time.Second)
		}
	}, func(Result) {
		if s.Block(other) != "" {
			s.t.Errorf("%s is still in the code", other)
		}
	})
}
