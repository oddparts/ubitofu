// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package coverage

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"oddparts.dev/ubitofu/internal/policy"
)

// The table is cut to the tested release, whose attributes livetest compares
// with the real provider.
func TestTableMatchesTestedProvider(t *testing.T) {
	pins, err := os.ReadFile("../../tests/controllertest/pins.py")
	if err != nil {
		t.Fatal(err)
	}
	pinned := regexp.MustCompile(`(?m)^PROVIDER_VERSION = "([^"]+)"`).FindSubmatch(pins)
	if pinned == nil || string(pinned[1]) != ProviderVersion {
		t.Fatalf("the table is for provider %s, pins.py tests %q: run wiregen again", ProviderVersion, pinned)
	}
	listing, err := os.ReadFile("testdata/provider-attributes.txt")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(listing)), "\n")
	if lines[0] != "version "+ProviderVersion {
		t.Fatalf("the attribute listing starts %q: run wiregen again", lines[0])
	}
	types := map[string]bool{}
	for _, line := range lines[1:] {
		typ, _, _ := strings.Cut(line, " ")
		types[typ] = true
	}
	for typ, attributes := range surfaceTable {
		if _, ok := policy.For(typ); !ok || !types[typ] {
			t.Errorf("%s: in the table, but ubitofu or the release has no such type", typ)
		}
		for attribute := range attributes {
			if !slices.Contains(lines, typ+" "+attribute) {
				t.Errorf("%s.%s: in the table, not in the release", typ, attribute)
			}
		}
	}
	for _, typ := range policy.Types() {
		if len(surfaceTable[typ]) == 0 {
			t.Errorf("%s: no paths", typ)
		}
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
