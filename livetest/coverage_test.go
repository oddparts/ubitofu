// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

type schemaBlock struct {
	Attributes map[string]schemaAttribute `json:"attributes"`
	BlockTypes map[string]struct {
		Block schemaBlock `json:"block"`
	} `json:"block_types"`
}

type schemaAttribute struct {
	NestedType *schemaBlock `json:"nested_type"`
}

func (b schemaBlock) paths(prefix string) []string {
	var out []string
	for name, a := range b.Attributes {
		out = append(out, prefix+name)
		if a.NestedType != nil {
			out = append(out, a.NestedType.paths(prefix+name+".")...)
		}
	}
	for name, nested := range b.BlockTypes {
		out = append(out, prefix+name)
		out = append(out, nested.Block.paths(prefix+name+".")...)
	}
	return out
}

// ubitofu's coverage table is cut to this listing, so it has to be the provider's.
func TestProviderAttributes(t *testing.T) {
	s := &Sandbox{t: t, Dir: t.TempDir(), env: append(os.Environ(), tofuEnv...)}
	s.write("providers.tf", requirements())
	s.tofu("init", "-input=false", "-no-color")
	var doc struct {
		Schemas map[string]struct {
			Resources map[string]struct {
				Block schemaBlock `json:"block"`
			} `json:"resource_schemas"`
		} `json:"provider_schemas"`
	}
	if err := json.Unmarshal(s.tofu("providers", "schema", "-json"), &doc); err != nil {
		t.Fatal(err)
	}
	got := []string{"version " + pinnedVersion}
	resources := doc.Schemas[providerSource].Resources
	for _, typ := range slices.Sorted(maps.Keys(resources)) {
		for _, path := range slices.Sorted(slices.Values(resources[typ].Block.paths(""))) {
			got = append(got, typ+" "+path)
		}
	}
	want, err := os.ReadFile("../internal/coverage/testdata/provider-attributes.txt")
	if err != nil {
		t.Fatal(err)
	}
	listed := strings.Split(strings.TrimSpace(string(want)), "\n")
	for _, line := range got {
		if !slices.Contains(listed, line) {
			t.Errorf("provider %s has %s, the table does not; run wiregen again", providerVersion, line)
		}
	}
	for _, line := range listed {
		if !slices.Contains(got, line) {
			t.Errorf("the table has %s, provider %s does not; run wiregen again", line, providerVersion)
		}
	}
}
