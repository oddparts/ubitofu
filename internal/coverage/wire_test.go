// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package coverage

import (
	"os"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
	"golang.org/x/mod/modfile"
)

func TestProviderVersionIsThePinnedOne(t *testing.T) {
	data, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	mod, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range mod.Require {
		if r.Mod.Path == "oddparts.dev/terraform-provider-unifi" {
			if got := strings.TrimPrefix(r.Mod.Version, "v"); got != ProviderVersion {
				t.Errorf("go.mod provider is %s, want %s", got, ProviderVersion)
			}
			return
		}
	}
	t.Fatal("go.mod has no oddparts.dev/terraform-provider-unifi requirement")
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
