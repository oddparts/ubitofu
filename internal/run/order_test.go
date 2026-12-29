// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

func TestReordered(t *testing.T) {
	str := func(s string) value.Value { return value.FromCty(cty.StringVal(s)) }
	zoned := func(zone string) value.Value { return value.Object(map[string]value.Value{"zone_id": str(zone)}) }
	// "a1 b2" is policies a and b at 10001 and 10002; "a!1" is a at 40001.
	policies := func(typ, was, now string) []tofu.Change {
		at := func(s string) map[string]value.Value {
			out := map[string]value.Value{}
			for field := range strings.FieldsSeq(s) {
				index, digits := int64(10000), field[1:]
				if after, ok := strings.CutPrefix(digits, "!"); ok {
					index, digits = afterPredefined, after
				}
				var n int64
				_, _ = fmt.Sscan(digits, &n)
				out[field[:1]] = value.Object(map[string]value.Value{
					"id": str(field[:1]), "index": value.FromCty(cty.NumberIntVal(index + n)),
					"source": zoned("z1"), "destination": zoned("z2"),
				})
			}
			return out
		}
		var out []tofu.Change
		live := at(now)
		for name, base := range at(was) {
			out = append(out, tofu.Change{Address: name, Type: typ, Base: base, Desired: base, Live: live[name]})
		}
		return out
	}
	list := func(ids string) value.Value {
		var out []value.Value
		for id := range strings.FieldsSeq(ids) {
			out = append(out, str(id))
		}
		return value.List(out...)
	}
	const policy, qos = "unifi_firewall_policy", "unifi_qos_rule"
	for name, tt := range map[string]struct {
		typ, was, now string
		order         string // what the order resource's state lists before the predefined ones
		want          string
	}{
		"unmoved":                      {policy, "a1 b2 c3", "a1 b2 c3", "", ""},
		"renumbered":                   {policy, "a1 b2 c3", "a4 b5 c6", "", ""},
		"last to first":                {policy, "a1 b2 c3", "c1 a2 b3", "", "c"},
		"first to last":                {policy, "a1 b2 c3", "b1 c2 a3", "", "a"},
		"behind the predefined ones":   {policy, "a1", "a!1", "", "a"},
		"no position twice in state":   {policy, "a1 b1", "a2 b1", "", ""},
		"QoS rules":                    {qos, "a1 b2 c3", "c1 a2 b3", "", "c"},
		"QoS rules have no far side":   {qos, "a1", "a!1", "", ""},
		"listed ones only":             {policy, "a1 b2 c3", "b1 a2 c3", "a b", ""},
		"listed one across the rest":   {policy, "a1 b2", "a!1 b2", "a b", ""},
		"unlisted past listed":         {policy, "a1 b2 c3", "c1 a2 b3", "a b", "c"},
		"applying an order is no move": {policy, "a1 c2 b3", "b1 c2 a3", "b a", ""},
	} {
		t.Run(name, func(t *testing.T) {
			plan := tofu.Plan{Changes: policies(tt.typ, tt.was, tt.now)}
			if tt.order != "" {
				o := value.Object(map[string]value.Value{
					"source_zone_id": str("z1"), "destination_zone_id": str("z2"), "before_predefined_ids": list(tt.order),
				})
				plan.Changes = append(plan.Changes, tofu.Change{Type: "unifi_firewall_policy_order", Base: o, Live: o})
			}
			var got []string
			for _, d := range reordered(plan) {
				got = append(got, d.Address)
			}
			slices.Sort(got)
			if strings.Join(got, " ") != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

const ordered3 = `resource "unifi_firewall_policy" "a" {
  name = "a"
}

resource "unifi_firewall_policy" "b" {
  name = "b"
}

resource "unifi_firewall_policy" "c" {
  name = "c"
}
`

const orderOfAB = `
resource "unifi_firewall_policy_order" "out" {
  source_zone_id      = "z1"
  destination_zone_id = "z2"
  before_predefined_ids = [
    unifi_firewall_policy.a.id, # first
    unifi_firewall_policy.b.id,
  ]
}
`

func TestPolicyOrder(t *testing.T) {
	policies := func(files string) *site {
		s := newSite(t, map[string]string{"main.tf": files})
		for i, name := range []string{"a", "b", "c"} {
			s.has("unifi_firewall_policy."+name, object{
				"id": "p" + name, "name": name, "index": 10000 + i,
				"source": object{"zone_id": "z1"}, "destination": object{"zone_id": "z2"},
			})
		}
		return s
	}
	t.Run("without an order in the code", func(t *testing.T) {
		s := policies(ordered3)
		s.ui("unifi_firewall_policy.c", "index", 9999)
		rep := run(t, s.options())
		if rep.Err != nil || rep.Changed || rep.Exit(true) != 0 {
			t.Fatalf("%v %v\n%s", rep.Err, rep.ChangedPaths, human(rep))
		}
		if text := human(rep); !strings.Contains(text, "unifi_firewall_policy.c") || !strings.Contains(text, "Moved to another position") ||
			strings.Contains(text, "unifi_firewall_policy.a") {
			t.Errorf("the report:\n%s", text)
		}
	})
	t.Run("with one", func(t *testing.T) {
		s := policies(ordered3 + orderOfAB)
		const order = "unifi_firewall_policy_order.out"
		s.world.State[order] = object{
			"id": "z1:z2", "source_zone_id": "z1", "destination_zone_id": "z2", "before_predefined_ids": []any{"pa", "pb"},
		}
		s.world.Live[order] = s.world.State[order]
		s.ui("unifi_firewall_policy.a", "index", 10001)
		s.ui("unifi_firewall_policy.b", "index", 10000)
		s.ui(order, "before_predefined_ids", []any{"pb", "pa"})
		rep := run(t, s.options())
		if rep.Err != nil || !rep.Changed || rep.Exit(false) != 0 {
			t.Fatalf("%v\n%s", rep.Err, human(rep))
		}
		if text := human(rep); strings.Contains(text, "Moved to another position") {
			t.Errorf("a captured move is reported twice:\n%s", text)
		}
		got := s.read("main.tf")
		if a, b := strings.Index(got, "unifi_firewall_policy.a.id, # first"), strings.Index(got, "unifi_firewall_policy.b.id"); a < b || b < 0 {
			t.Errorf("the code:\n%s", got)
		}
	})
}
