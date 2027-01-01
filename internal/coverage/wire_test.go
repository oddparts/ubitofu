// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package coverage

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

func TestProviderVersionIsThePinnedOne(t *testing.T) {
	data, err := os.ReadFile("../compat/compat.json")
	if err != nil {
		t.Fatal(err)
	}
	var compat struct {
		Provider string `json:"provider"`
	}
	if err := json.Unmarshal(data, &compat); err != nil {
		t.Fatal(err)
	}
	if compat.Provider != ProviderVersion {
		t.Errorf("compat.json provider is %s, want %s", compat.Provider, ProviderVersion)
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
