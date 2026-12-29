// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package coverage

import (
	"os"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

func TestProviderVersionIsThePinnedOne(t *testing.T) {
	pins, err := os.ReadFile("../../tests/controllertest/pins.py")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pins), "\nPROVIDER_VERSION = \""+ProviderVersion+"\"\n") {
		t.Errorf("pins.py does not test provider %s", ProviderVersion)
	}
}

func TestProvidedFollowsTheInstalledSchema(t *testing.T) {
	optional := &tfjson.SchemaAttribute{Optional: true}
	set, readOnly := Provided(map[string]*tfjson.SchemaBlock{
		// An old release: it has no passphrase, and only reads the name.
		"unifi_wlan":   {Attributes: map[string]*tfjson.SchemaAttribute{"name": {Computed: true}, "hide_ssid": optional}},
		"unifi_future": {},
		"random_pet":   {Attributes: map[string]*tfjson.SchemaAttribute{"name": optional}},
	})
	if got := set["unifi_wlan"]; !slices.Equal(got, []string{"hide_ssid"}) {
		t.Errorf("settable: %q", got)
	}
	if got := readOnly["unifi_wlan"]; !slices.Equal(got, []string{"name"}) {
		t.Errorf("read only: %q", got)
	}
	if _, ok := set["unifi_future"]; !ok || len(set) != 2 {
		t.Errorf("types: %v", set)
	}
}
