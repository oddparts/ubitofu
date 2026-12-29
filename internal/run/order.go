// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"cmp"
	"slices"

	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

// The first index UniFi gives a firewall policy that follows the predefined ones.
const afterPredefined = 40000

// rule is one object whose position only UniFi sets.
type rule struct {
	tofu.Change
	id       string
	was, now float64
	listed   bool // by a unifi_firewall_policy_order, whose own change is captured
}

func (r rule) crossed() bool {
	return r.Type == "unifi_firewall_policy" && (r.was < afterPredefined) != (r.now < afterPredefined)
}

// reordered reports the rules moved in UniFi. Their index is read-only, so the
// merge drops it, and a move would otherwise go unseen.
func reordered(plan tofu.Plan) []merge.Decision {
	groups := map[[4]string][]rule{}
	orders := map[[4]string][]value.Value{}
	for _, c := range plan.Changes {
		if c.Importing || c.Base.Kind() != value.KindObject || c.Live.Kind() != value.KindObject {
			continue
		}
		of := [4]string{c.Type, text(c.Live, "site")}
		switch c.Type {
		case "unifi_firewall_policy_order":
			of[0], of[2], of[3] = "unifi_firewall_policy", text(c.Live, "source_zone_id"), text(c.Live, "destination_zone_id")
			orders[of] = append(orders[of], c.Base)
			continue
		case "unifi_firewall_policy":
			source, destination := zones(c.Live)
			if a, b := zones(c.Base); a != source || b != destination {
				continue
			}
			of[2], of[3] = source, destination
		case "unifi_qos_rule":
		default:
			continue
		}
		was, wasOK := number(c.Base, "index")
		now, nowOK := number(c.Live, "index")
		if wasOK && nowOK {
			groups[of] = append(groups[of], rule{Change: c, id: text(c.Live, "id"), was: was, now: now})
		}
	}
	var out []merge.Decision
	for of, rules := range groups {
		slices.SortFunc(rules, func(a, b rule) int { return cmp.Or(cmp.Compare(a.was, b.was), cmp.Compare(a.now, b.now)) })
		for _, order := range orders[of] {
			rules = ordered(rules, order)
		}
		for _, r := range moved(rules) {
			out = append(out, merge.Decision{
				Kind: merge.Info, Reason: merge.Reordered, Address: r.Address, Type: r.Type, Path: "index",
				Old: r.Base.Members()["index"], New: r.Live.Members()["index"],
			})
		}
	}
	return out
}

func zones(policy value.Value) (source, destination string) {
	return text(policy.Members()["source"], "zone_id"), text(policy.Members()["destination"], "zone_id")
}

func number(object value.Value, name string) (float64, bool) {
	v, ok := object.Members()[name].Cty()
	if !ok || v.IsNull() || v.Type() != cty.Number {
		return 0, false
	}
	n, _ := v.AsBigFloat().Float64()
	return n, true
}

// ordered puts the rules a policy order lists in its state's order, among the
// positions they hold. Applying one leaves the old indexes in the policies' state.
func ordered(rules []rule, order value.Value) []rule {
	byID := map[string]rule{}
	for _, r := range rules {
		byID[r.id] = r
	}
	var listed []rule
	for _, side := range []string{"before_predefined_ids", "after_predefined_ids"} {
		for _, element := range order.Members()[side].Elements() {
			id, _ := element.Cty()
			if id.IsNull() || id.Type() != cty.String {
				continue
			}
			if r, ok := byID[id.AsString()]; ok {
				r.listed = true
				listed = append(listed, r)
				delete(byID, r.id)
			}
		}
	}
	out := slices.Clone(rules)
	for i, r := range rules {
		if _, unlisted := byID[r.id]; !unlisted {
			out[i], listed = listed[0], listed[1:]
		}
	}
	return out
}

// moved is the fewest rules whose move explains the new order. rules is in the
// old one. A move among listed rules only is left to their policy order.
func moved(rules []rule) []rule {
	var out, stayed []rule
	for _, r := range rules {
		if !r.crossed() {
			stayed = append(stayed, r)
		} else if !r.listed {
			out = append(out, r)
		}
	}
	// The longest run that is still in order, ending at each rule.
	length, previous, end := make([]int, len(stayed)), make([]int, len(stayed)), -1
	for i, r := range stayed {
		length[i], previous[i] = 1, -1
		for j, before := range stayed[:i] {
			if before.now <= r.now && length[j] >= length[i] {
				length[i], previous[i] = length[j]+1, j
			}
		}
		if end < 0 || length[i] > length[end] {
			end = i
		}
	}
	kept := map[int]bool{}
	for ; end >= 0; end = previous[end] {
		kept[end] = true
	}
	for i, r := range stayed {
		if kept[i] {
			continue
		}
		for j, other := range stayed {
			passed := i < j && r.now > other.now || i > j && r.now < other.now
			if passed && (!r.listed || !other.listed) {
				out = append(out, r)
				break
			}
		}
	}
	return out
}
