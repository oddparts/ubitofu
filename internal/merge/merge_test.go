// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package merge

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/base"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

type m = map[string]value.Value

var (
	null    = value.Null()
	unknown = value.Unknown()
)

func str(s string) value.Value                 { return value.FromCty(cty.StringVal(s)) }
func num(n int64) value.Value                  { return value.FromCty(cty.NumberIntVal(n)) }
func secret(s string) value.Value              { return value.Secret(str(s)) }
func obj(members m) value.Value                { return value.Object(members) }
func list(elements ...value.Value) value.Value { return value.List(elements...) }
func name(s string) value.Value                { return obj(m{"name": str(s)}) }
func port(i int64, profile string) value.Value {
	return obj(m{"index": num(i), "profile": str(profile)})
}

const addr = "unifi_network.a"

func object(state, desired, live value.Value) Object {
	return Object{
		Change: tofu.Change{Address: addr, Base: state, Desired: desired, Live: live},
		Type:   "unifi_network", Key: "a", Listing: Listed,
	}
}

func lines(r Result) []string {
	kinds := map[Kind]string{Info: "info", Attention: "attention", Capture: "capture", Delete: "delete", Adopt: "adopt"}
	var out []string
	for _, d := range r.Decisions {
		s := kinds[d.Kind] + " " + d.Reason
		if d.Path != "" {
			s += " " + d.Path
		}
		if d.Kind == Capture || d.Reason == Unmanaged {
			s += fmt.Sprintf(" %v->%v", d.Old, d.New)
		}
		out = append(out, s)
	}
	return out
}

func records(records []Record) []string {
	var out []string
	for _, r := range records {
		out = append(out, fmt.Sprintf("%s %v %v %v", r.Path, r.State, r.Live, r.NeedsEdit))
	}
	return out
}

func check(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got %q\nwant %q", what, got, want)
	}
}

func TestSettings(t *testing.T) {
	ports := map[string]string{"port_override": "index"}
	tests := []struct {
		name                 string
		state, desired, live value.Value
		with                 func(*Object)
		want                 []string
		records              []string
	}{
		{
			name: "in sync", state: name("a"), desired: name("a"), live: name("a"),
			records: []string{`name "a" "a" false`},
		},
		{
			name: "UniFi edit", state: name("a"), desired: name("a"), live: name("b"),
			want: []string{`capture live_only_change name "a"->"b"`}, records: []string{`name "a" "b" true`},
		},
		{name: "code edit", state: name("a"), desired: name("b"), live: name("a")},
		{
			name: "code already equals UniFi", state: name("a"), desired: name("b"), live: name("b"),
			records: []string{`name "a" "b" false`},
		},
		{
			name: "both edited", state: name("a"), desired: name("b"), live: name("c"),
			want: []string{"attention concurrent_value_conflict name"},
		},
		{
			name:    "a conflict holds the object's other edits",
			state:   obj(m{"name": str("a"), "note": str("a"), "vlan": num(1)}),
			desired: obj(m{"name": str("b"), "note": str("a"), "vlan": num(1)}),
			live:    obj(m{"name": str("c"), "note": str("b"), "vlan": num(1)}),
			want:    []string{"attention concurrent_value_conflict name", "info held_for_object note"},
			records: []string{`vlan 1 1 false`},
		},
		{
			name:    "objects merge by member",
			state:   obj(m{"dhcp": obj(m{"start": num(1), "stop": num(2)})}),
			desired: obj(m{"dhcp": obj(m{"start": num(1), "stop": num(3)})}),
			live:    obj(m{"dhcp": obj(m{"start": num(4), "stop": num(2)})}),
			want:    []string{"capture live_only_change dhcp.start 1->4"}, records: []string{`dhcp.start 1 4 true`},
		},
		{
			name:  "odd map key",
			state: obj(m{"tags": obj(m{"a.b": str("x")})}), desired: obj(m{"tags": obj(m{"a.b": str("x")})}),
			live: obj(m{"tags": obj(m{})}),
			want: []string{`capture live_only_change tags["a.b"] "x"->null`}, records: []string{`tags["a.b"] "x" null true`},
		},
		{name: "unknown code value, UniFi unchanged", state: name("a"), desired: obj(m{"name": unknown}), live: name("a")},
		{
			name: "unknown code value, UniFi edit", state: name("a"), desired: obj(m{"name": unknown}), live: name("b"),
			want: []string{"attention computed_or_unknown name"},
		},
		{
			name:  "unknown inside a list may hide a UniFi edit",
			state: obj(m{"l": list(str("a"), str("x"))}), desired: obj(m{"l": list(unknown, str("y"))}),
			live: obj(m{"l": list(str("b"), str("y"))}),
			want: []string{"attention computed_or_unknown l"},
		},
		{
			name: "unwritten and unknown", state: name("a"), desired: obj(m{"name": unknown}), live: name("b"),
			with: func(o *Object) { o.Omitted = map[string]bool{"name": true} },
			want: []string{`info unmanaged_change name "a"->"b"`},
		},

		{
			name:  "withheld secret",
			state: obj(m{"psk": secret("s")}), desired: obj(m{"psk": secret("s")}), live: obj(m{"psk": secret("")}),
			want: []string{"info secret_suppressed psk"},
		},
		{
			name:  "withheld secret missing from the live object",
			state: obj(m{"psk": secret("s")}), desired: obj(m{"psk": secret("s")}), live: obj(m{}),
			want: []string{"info secret_suppressed psk"},
		},
		{
			name: "secret nobody has", state: obj(m{"psk": unknown}), desired: obj(m{"psk": unknown}), live: obj(m{"psk": unknown}),
			with: func(o *Object) { o.Omitted = map[string]bool{"psk": true} },
		},
		{
			name:  "secret changed in UniFi",
			state: obj(m{"psk": secret("s")}), desired: obj(m{"psk": secret("s")}), live: obj(m{"psk": secret("t")}),
			want: []string{"attention live_secret_change_uncapturable psk"},
		},
		{
			name:  "secret changed in code",
			state: obj(m{"psk": secret("s")}), desired: obj(m{"psk": secret("t")}), live: obj(m{"psk": secret("s")}),
		},
		{
			name:  "secret updated in both",
			state: obj(m{"psk": secret("s")}), desired: obj(m{"psk": secret("t")}), live: obj(m{"psk": secret("t")}),
		},
		{
			name:  "code would overwrite a secret never read before",
			state: obj(m{"psk": unknown}), desired: obj(m{"psk": secret("s")}), live: obj(m{"psk": secret("t")}),
			want: []string{"attention live_secret_change_uncapturable psk"},
		},
		{
			name:    "secret changed inside a list",
			state:   obj(m{"servers": list(obj(m{"ip": str("x"), "key": secret("s")}))}),
			desired: obj(m{"servers": list(obj(m{"ip": str("x"), "key": secret("s")}))}),
			live:    obj(m{"servers": list(obj(m{"ip": str("y"), "key": secret("t")}))}),
			want:    []string{"attention live_secret_change_uncapturable servers"},
		},

		{
			name:  "UniFi set what the code never wrote",
			state: obj(m{"note": null}), desired: obj(m{"note": null}), live: obj(m{"note": str("x")}),
			with: func(o *Object) { o.Omitted = map[string]bool{"note": true} },
			want: []string{`capture live_only_change note null->"x"`}, records: []string{`note null "x" true`},
		},
		{
			name: "plan keeps the computed value", state: name("a"), desired: name("b"), live: name("b"),
			with: func(o *Object) { o.Omitted = map[string]bool{"name": true} },
			want: []string{`info unmanaged_change name "a"->"b"`},
		},
		{
			name: "ignore_changes", state: name("a"), desired: name("b"), live: name("b"),
			with: func(o *Object) { o.Ignored = map[string]bool{"name": true} },
			want: []string{"info ignored_change name"},
		},
		{
			name:  "ignore_changes all",
			state: obj(m{"x": obj(m{"y": num(1)})}), desired: obj(m{"x": obj(m{"y": num(2)})}), live: obj(m{"x": obj(m{"y": num(2)})}),
			with: func(o *Object) { o.Ignored = map[string]bool{"": true} },
			want: []string{"info ignored_change x.y"},
		},

		{
			name:    "keyed elements merge by key, not position",
			state:   obj(m{"port_override": list(port(1, "a"), port(2, "a"))}),
			desired: obj(m{"port_override": list(port(2, "a"), port(1, "c"))}),
			live:    obj(m{"port_override": list(port(1, "a"), port(2, "b"))}),
			with:    func(o *Object) { o.Keys = ports },
			want:    []string{`capture live_only_change port_override[index=2].profile "a"->"b"`},
			records: []string{
				`port_override[index=1].index 1 1 false`, `port_override[index=2].index 2 2 false`,
				`port_override[index=2].profile "a" "b" true`,
			},
		},
		{
			name:    "keyed element added and removed in UniFi",
			state:   obj(m{"port_override": list(port(1, "a"))}),
			desired: obj(m{"port_override": list(port(1, "a"))}),
			live:    obj(m{"port_override": list(port(2, "a"))}),
			with:    func(o *Object) { o.Keys = ports },
			want: []string{
				`capture live_only_change port_override[index=1] {"index":1,"profile":"a"}->null`,
				`capture live_only_change port_override[index=2] null->{"index":2,"profile":"a"}`,
			},
			records: []string{
				`port_override[index=1] {"index":1,"profile":"a"} null true`,
				`port_override[index=2] null {"index":2,"profile":"a"} true`,
			},
		},
		{
			name:    "duplicate element key",
			state:   obj(m{"port_override": list(port(1, "a"))}),
			desired: obj(m{"port_override": list(port(1, "a"))}),
			live:    obj(m{"port_override": list(port(1, "a"), port(1, "b"))}),
			with:    func(o *Object) { o.Keys = ports },
			want:    []string{"attention unstable_collection_identity port_override"},
		},
		{
			name:    "unkeyed list is one setting",
			state:   obj(m{"l": list(str("a"), str("b"))}),
			desired: obj(m{"l": list(str("c"), str("b"))}),
			live:    obj(m{"l": list(str("a"), str("d"))}),
			want:    []string{"attention concurrent_value_conflict l"},
		},
	}
	for _, tt := range tests {
		o := object(tt.state, tt.desired, tt.live)
		if tt.with != nil {
			tt.with(&o)
		}
		got := Decide(Input{Objects: []Object{o}})
		check(t, tt.name, lines(got), tt.want...)
		if tt.records != nil || tt.want != nil {
			check(t, tt.name+" records", records(got.Records), tt.records...)
		}
		if s := fmt.Sprintf("%v", got); strings.Contains(s, `"s"`) || strings.Contains(s, `"t"`) {
			t.Errorf("%s: secret printed: %s", tt.name, s)
		}
	}
}

func TestObjects(t *testing.T) {
	a, b := name("a"), name("b")
	id := func(s string) value.Value { return obj(m{"id": str(s)}) }
	tests := []struct {
		name                 string
		state, desired, live value.Value
		with                 func(*Object)
		want                 []string
	}{
		{name: "code creates", state: null, desired: a, live: null, want: []string{"info pending_create"}},
		{
			name: "code creates a device", state: null, desired: a, live: null,
			with: func(o *Object) { o.NoCreate = true }, want: []string{"attention forbidden_device_create"},
		},
		{name: "code deletes", state: a, desired: null, live: a, want: []string{"info pending_delete"}},
		{
			name: "code deletes what UniFi edited", state: a, desired: null, live: b,
			want: []string{"attention delete_modify_conflict"},
		},
		{name: "deleted on both sides", state: a, desired: null, live: null},
		{
			name: "deleted, listing incomplete", state: a, desired: a, live: null,
			with: func(o *Object) { o.Listing = ListingIncomplete },
			want: []string{"attention stale_controller_observation"},
		},
		{
			name: "refresh lost it but it is listed", state: a, desired: a, live: null,
			want: []string{"attention stale_controller_observation"},
		},
		{
			name: "listing lacks it but refresh kept it", state: a, desired: a, live: a,
			with: func(o *Object) { o.Listing = NotListed },
		},
		{
			name: "deleted, type that asks", state: a, desired: a, live: null,
			with: func(o *Object) { o.Listing, o.AskOnDelete = NotListed, true },
			want: []string{"attention controller_resource_deleted"},
		},
		{
			name: "provider moved to a new id", state: id("1"), desired: id("1"), live: id("2"),
			want: []string{"attention controller_id_changed"},
		},
	}
	for _, tt := range tests {
		o := object(tt.state, tt.desired, tt.live)
		if tt.with != nil {
			tt.with(&o)
		}
		check(t, tt.name, lines(Decide(Input{Objects: []Object{o}})), tt.want...)
	}
}

func TestOneObjectDoesNotBlockAnother(t *testing.T) {
	bad := object(name("a"), name("b"), name("c"))
	good := object(name("a"), name("a"), name("b"))
	good.Address = "unifi_network.b"
	got := Decide(Input{Objects: []Object{good, bad}})
	check(t, "decisions", lines(got), "attention concurrent_value_conflict name", `capture live_only_change name "a"->"b"`)
	check(t, "records", records(got.Records), `name "a" "b" true`)
}

func deletions(n, kept int, typ string) []Object {
	var out []Object
	for i := range n + kept {
		o := object(name("a"), name("a"), null)
		o.Address, o.Type, o.Listing = fmt.Sprintf("%s.%d", typ, i), typ, NotListed
		if i >= n {
			o.Live, o.Listing = o.Base, Listed
		}
		out = append(out, o)
	}
	return out
}

func TestDeletionLimit(t *testing.T) {
	const (
		limit4 = "not deleted: 5 objects were deleted in UniFi, which is at or over the limit of 5. " +
			"If that is right, rerun with --allow-delete unifi_a.1."
		every = "not deleted: every unifi_a was deleted in UniFi (1). If that is right, rerun with --allow-delete unifi_a.0."
	)
	count := func(r Result, kind Kind) (n int) {
		for _, d := range r.Decisions {
			if d.Kind == kind {
				n++
			}
		}
		return n
	}
	tests := []struct {
		name          string
		objects       []Object
		allow         []string
		limit         int
		deleted, held int
		message       string
	}{
		{name: "four", objects: deletions(4, 1, "unifi_a"), deleted: 4},
		{name: "five", objects: deletions(5, 1, "unifi_a"), held: 5, message: limit4},
		{name: "six", objects: deletions(6, 1, "unifi_a"), held: 6},
		{name: "five across types", objects: append(deletions(3, 1, "unifi_a"), deletions(2, 1, "unifi_b")...), held: 5},
		{
			name: "allowing one releases only that one", objects: deletions(5, 1, "unifi_a"),
			allow: []string{"unifi_a.0"}, deleted: 1, held: 4, message: limit4,
		},
		{
			name: "allowing all", objects: deletions(5, 1, "unifi_a"), deleted: 5,
			allow: []string{"unifi_a.0", "unifi_a.1", "unifi_a.2", "unifi_a.3", "unifi_a.4"},
		},
		{name: "the only one of a type", objects: deletions(1, 0, "unifi_a"), held: 1, message: every},
		{name: "every one of a type", objects: append(deletions(2, 0, "unifi_a"), deletions(0, 3, "unifi_b")...), held: 2},
		{name: "five under a limit of six", objects: deletions(5, 1, "unifi_a"), limit: 6, deleted: 5},
		{name: "two at a limit of two", objects: deletions(2, 1, "unifi_a"), limit: 2, held: 2},
		{name: "every one of a type under a high limit", objects: deletions(2, 0, "unifi_a"), limit: 99, held: 2},
		{name: "allowed only one", objects: deletions(1, 0, "unifi_a"), allow: []string{"unifi_a.0"}, deleted: 1},
	}
	for _, tt := range tests {
		got := Decide(Input{Objects: tt.objects, AllowDelete: tt.allow, DeletionLimit: tt.limit})
		if d, h := count(got, Delete), count(got, Attention); d != tt.deleted || h != tt.held {
			t.Errorf("%s: %d deleted and %d held, want %d and %d", tt.name, d, h, tt.deleted, tt.held)
		}
		if tt.message != "" {
			i := slices.IndexFunc(got.Decisions, func(d Decision) bool { return d.Message == tt.message })
			if i < 0 {
				t.Errorf("%s: no message %q in %+v", tt.name, tt.message, got.Decisions)
			}
		}
	}
}

// The code changed an object that UniFi deleted: deleting it would lose the change.
func TestDeletedInUniFiAndChangedInCode(t *testing.T) {
	state := obj(m{"id": str("1"), "name": str("a"), "note": str("x"), "psk": secret("s"), "p": list(port(1, "a")), "l": list(str("a"))})
	planned := func(change m) value.Value { // as a plan to create it again
		out := state.Members()
		out["id"] = unknown
		for k, v := range change {
			out[k] = v
		}
		return obj(out)
	}
	captured := &base.File{}
	captured.Record(addr, "p[index=1].profile", str("a"), str("b"))
	for _, tt := range []struct {
		name string
		code m
		with func(*Object)
		base *base.File
		want string
	}{
		{name: "unchanged", want: "delete controller_resource_deleted"},
		{name: "a value changed", code: m{"note": str("y")}, want: "attention delete_modify_conflict"},
		{name: "a value removed", code: m{"note": null}, want: "attention delete_modify_conflict"},
		{name: "a secret changed", code: m{"psk": secret("t")}, want: "attention delete_modify_conflict"},
		{name: "a value only an apply gives", code: m{"note": unknown}, want: "attention delete_modify_conflict"},
		{name: "a secret only an apply gives", code: m{"psk": unknown}, want: "attention delete_modify_conflict"},
		{
			name: "a secret the code does not write", code: m{"psk": unknown}, want: "delete controller_resource_deleted",
			with: func(o *Object) { o.Omitted["psk"] = true },
		},
		{
			name: "a secret the provider withholds", code: m{"psk": unknown}, want: "delete controller_resource_deleted",
			with: func(o *Object) {
				was := o.Base.Members()
				was["psk"] = unknown
				o.Base = obj(was)
			},
		},
		{
			name: "a list with a value only an apply gives", code: m{"l": list(unknown)}, want: "attention delete_modify_conflict",
			with: func(o *Object) { o.Unresolved = map[string]bool{"l": true} },
		},
		{name: "a list with the provider's value", code: m{"l": list(unknown)}, want: "delete controller_resource_deleted"},
		{name: "an element changed", code: m{"p": list(port(1, "b"))}, want: "attention delete_modify_conflict"},
		{name: "a capture not applied", code: m{"p": list(port(1, "b"))}, base: captured, want: "delete controller_resource_deleted"},
		{name: "a capture changed since", code: m{"p": list(port(1, "c"))}, base: captured, want: "attention delete_modify_conflict"},
		{
			name: "ignore_changes", code: m{"note": str("y")}, want: "delete controller_resource_deleted",
			with: func(o *Object) { o.Ignored = map[string]bool{"note": true} },
		},
		{
			name: "the provider's own default", code: m{"note": str("y")}, want: "delete controller_resource_deleted",
			with: func(o *Object) { o.Omitted["note"] = true },
		},
	} {
		o := object(state, planned(tt.code), null)
		o.Listing, o.Keys, o.Omitted = NotListed, map[string]string{"p": "index"}, map[string]bool{"id": true}
		if tt.with != nil {
			tt.with(&o)
		}
		other := object(name("b"), name("b"), name("b"))
		other.Address = "unifi_network.b"
		in := Input{Objects: []Object{o, other}, Base: tt.base}
		check(t, tt.name, lines(Decide(in)), tt.want)
		in.AllowDelete = []string{addr}
		check(t, tt.name+", released", lines(Decide(in)), "delete controller_resource_deleted")
		in.AllowDelete, in.Released = nil, []string{addr}
		check(t, tt.name+", released before", lines(Decide(in)), tt.want)
	}
}

// Released one at a time, a batch must not fall under the limit.
func TestABatchStaysHeldUntilEachIsReleased(t *testing.T) {
	f := &base.File{}
	objects := deletions(5, 1, "unifi_a")
	next := func(allow ...string) (deleted []string) {
		got := Decide(Input{Objects: objects, Base: f, AllowDelete: allow})
		f.Held = got.Held
		for _, d := range got.Decisions {
			if d.Kind == Delete {
				deleted = append(deleted, d.Address)
				objects = slices.DeleteFunc(objects, func(o Object) bool { return o.Address == d.Address })
			}
		}
		return deleted
	}
	check(t, "at the limit", next())
	check(t, "one released", next("unifi_a.0"), "unifi_a.0")
	check(t, "the next run", next())
	objects[0].Listing = ListingIncomplete
	check(t, "not confirmed for one run", next())
	objects[0].Listing = NotListed
	// One is back in UniFi, so no longer part of the batch.
	objects[1].Live, objects[1].Listing = objects[1].Base, Listed
	check(t, "one restored", next())
	check(t, "held", f.Held, "unifi_a.1", "unifi_a.3", "unifi_a.4")
	check(t, "all released", next("unifi_a.1", "unifi_a.3", "unifi_a.4"), "unifi_a.1", "unifi_a.3", "unifi_a.4")
	check(t, "over", f.Held)
	objects[0].Live, objects[0].Listing = null, NotListed
	check(t, "deleted later, alone", next(), "unifi_a.2")
}

func TestIncompleteListsHoldDeletions(t *testing.T) {
	const waits = "attention deletion_waits"
	objects := deletions(1, 1, "unifi_a")
	check(t, "a type unread", lines(Decide(Input{Objects: objects, Unread: true})), waits)
	unproven := deletions(1, 1, "unifi_b")
	unproven[0].Listing = ListingIncomplete
	got := Decide(Input{Objects: append(objects, unproven...)})
	check(t, "one not confirmed", lines(got), waits, "attention stale_controller_observation")
	check(t, "held", got.Held)
	// Three confirmed and two not are five.
	unproven = deletions(2, 1, "unifi_b")
	unproven[0].Listing, unproven[1].Listing = ListingIncomplete, ListingIncomplete
	got = Decide(Input{Objects: append(deletions(3, 1, "unifi_a"), unproven...)})
	batch := []string{"unifi_a.0", "unifi_a.1", "unifi_a.2", "unifi_b.0", "unifi_b.1"}
	check(t, "held as a batch", got.Held, batch...)
	// A release does not reach the ones that were not confirmed.
	got = Decide(Input{Objects: append(deletions(3, 1, "unifi_a"), unproven...), AllowDelete: batch})
	check(t, "still held", got.Held, "unifi_b.0", "unifi_b.1")
}

// A release read back from a proposal is not a person looking at this run's lists.
func TestAnEarlierReleaseNeedsCompleteLists(t *testing.T) {
	addresses := []string{"unifi_a.0", "unifi_a.1", "unifi_a.2", "unifi_a.3", "unifi_a.4"}
	in := Input{Objects: deletions(5, 1, "unifi_a"), Released: addresses}
	check(t, "complete", lines(Decide(in)), slices.Repeat([]string{"delete controller_resource_deleted"}, 5)...)
	for name, allow := range map[string][]string{"changed code": nil, "same code": addresses} {
		in.Unread, in.AllowDelete = true, allow
		got := Decide(in)
		check(t, name, lines(got), slices.Repeat([]string{"attention deletion_waits"}, 5)...)
		check(t, name+", held", got.Held, addresses...)
	}
	in.Released, in.AllowDelete = nil, addresses
	check(t, "allowed now", lines(Decide(in)), slices.Repeat([]string{"delete controller_resource_deleted"}, 5)...)
}

func TestACreateOfWhatUniFiHasNeedsAPerson(t *testing.T) {
	o := object(null, name("a"), null)
	check(t, "new", lines(Decide(Input{Objects: []Object{o}})), "info pending_create")
	o.Exists = true
	check(t, "known", lines(Decide(Input{Objects: []Object{o}})), "attention create_of_existing_object")
}

// The base file holds no secret, so nothing shows whether UniFi or the code moved.
func TestAPendingImportNeverOverwritesASecret(t *testing.T) {
	account := func(psk value.Value) value.Value { return obj(m{"name": str("a"), "password": psk, "keys": list(psk)}) }
	const changed = "attention live_secret_change_uncapturable "
	o := object(null, account(secret("live")), account(secret("live")))
	o.Importing = true
	check(t, "same", lines(Decide(Input{Objects: []Object{o}})))
	o.Desired = account(secret("old"))
	check(t, "rotated", lines(Decide(Input{Objects: []Object{o}})), changed+"keys", changed+"password")
}

func TestChangedID(t *testing.T) {
	gone := func(address, key string) Object {
		o := object(name("a"), name("a"), null)
		o.Address, o.Key, o.Listing = address, key, NotListed
		return o
	}
	fresh := func(id, key string) UnmanagedObject {
		return UnmanagedObject{Type: "unifi_network", ImportID: id, Key: key, Adopt: true}
	}
	const changed, ambiguous = "attention controller_id_changed", "attention controller_id_change_ambiguous"
	tests := []struct {
		name      string
		objects   []Object
		unmanaged []UnmanagedObject
		want      []string
	}{
		{"same key", []Object{gone("n.a", "a")}, []UnmanagedObject{fresh("2", "a")}, []string{changed, changed}},
		{
			"policy would not adopt it",
			[]Object{gone("n.a", "a")},
			[]UnmanagedObject{{Type: "unifi_network", ImportID: "2", Key: "a"}},
			[]string{changed, changed},
		},
		{
			"two candidates",
			[]Object{gone("n.a", "a")},
			[]UnmanagedObject{fresh("2", "a"), fresh("3", "a")},
			[]string{ambiguous, ambiguous, ambiguous},
		},
		{
			"no key on the old side",
			[]Object{gone("n.a", "")},
			[]UnmanagedObject{fresh("2", "b")},
			[]string{ambiguous, ambiguous},
		},
		{
			"no key on the new side",
			[]Object{gone("n.a", "a")},
			[]UnmanagedObject{fresh("2", "")},
			[]string{ambiguous, ambiguous},
		},
		{
			"different key",
			[]Object{gone("n.a", "a")},
			[]UnmanagedObject{fresh("2", "b")},
			[]string{"adopt live_resource_new", "attention deletion_limit"},
		},
		{"not adoptable", nil, []UnmanagedObject{{Type: "unifi_network", ImportID: "2"}}, nil},
	}
	for _, tt := range tests {
		check(t, tt.name, lines(Decide(Input{Objects: tt.objects, Unmanaged: tt.unmanaged})), tt.want...)
	}
}

// run decides one object and records as a caller whose edits all succeed does.
func run(t *testing.T, f *base.File, o Object, want ...string) {
	t.Helper()
	got := Decide(Input{Objects: []Object{o}, Base: f})
	check(t, "decisions", lines(got), want...)
	Prune(f, []Object{o})
	for _, r := range got.Records {
		f.Record(r.Address, r.Path, r.State, r.Live)
	}
}

func entries(t *testing.T, f *base.File) int {
	t.Helper()
	out, err := f.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(out), `"address"`)
}

func TestCaptureNotYetApplied(t *testing.T) {
	f := &base.File{}
	run(t, f, object(name("a"), name("a"), name("b")), `capture live_only_change name "a"->"b"`)
	run(t, f, object(name("a"), name("b"), name("c")), `capture live_only_change name "b"->"c"`)
	run(t, f, object(name("a"), name("d"), name("c")), "attention concurrent_value_conflict name")
	run(t, f, object(name("a"), name("c"), name("a")), `capture live_only_change name "c"->"a"`)
	if n := entries(t, f); n != 0 {
		t.Errorf("%d entries after UniFi went back", n)
	}
	run(t, f, object(name("a"), name("a"), name("b")), `capture live_only_change name "a"->"b"`)
	run(t, f, object(name("b"), name("b"), name("b")))
	if n := entries(t, f); n != 0 {
		t.Errorf("%d entries after apply", n)
	}
}

func TestCapturedElement(t *testing.T) {
	f := &base.File{}
	at := func(state, desired, live []value.Value) Object {
		o := object(obj(m{"p": list(state...)}), obj(m{"p": list(desired...)}), obj(m{"p": list(live...)}))
		o.Keys = map[string]string{"p": "index"}
		return o
	}
	one, two := []value.Value{port(1, "a")}, []value.Value{port(1, "b")}
	run(t, f, at(nil, nil, one), `capture live_only_change p[index=1] null->{"index":1,"profile":"a"}`)
	run(t, f, at(nil, one, two), `capture live_only_change p[index=1] {"index":1,"profile":"a"}->{"index":1,"profile":"b"}`)
	run(t, f, at(nil, two, nil), `capture live_only_change p[index=1] {"index":1,"profile":"b"}->null`)
	if n := entries(t, f); n != 0 {
		t.Errorf("%d entries", n)
	}
}

func TestPendingImport(t *testing.T) {
	importing := func(desired, live value.Value) Object {
		o := object(live, desired, live)
		o.Importing = true
		return o
	}
	both := func(a, note value.Value) value.Value { return obj(m{"name": a, "note": note}) }

	// Hand-written, no entry: a difference is a code change, unless the code is silent.
	f := &base.File{}
	run(t, f, importing(name("b"), name("a")))
	o := importing(obj(m{"note": null}), obj(m{"note": str("x")}))
	o.Omitted = map[string]bool{"note": true}
	run(t, f, o, `capture live_only_change note null->"x"`)

	// Adopted: the entries tell a second UniFi edit from a code edit.
	f = &base.File{}
	for _, r := range Adopted(addr, both(str("a"), null), nil, nil) {
		f.Record(r.Address, r.Path, r.State, r.Live)
	}
	run(t, f, importing(both(str("a"), null), both(str("b"), null)), `capture live_only_change name "a"->"b"`)
	run(t, f, importing(both(str("c"), null), both(str("d"), null)), "attention concurrent_value_conflict name")
	run(t, f, importing(both(str("b"), null), both(str("b"), null)))
	if n := entries(t, f); n != 1 {
		t.Errorf("%d entries while pending", n)
	}
	run(t, f, object(both(str("b"), null), both(str("b"), null), both(str("b"), null)))
	if n := entries(t, f); n != 0 {
		t.Errorf("%d entries after import", n)
	}
}

// Until the import is applied only the entry remembers the element as captured.
func TestElementAddedToPendingImport(t *testing.T) {
	f := &base.File{}
	at := func(code []value.Value, live value.Value) Object {
		o := object(obj(m{"p": list(live)}), obj(m{"p": list(code...)}), obj(m{"p": list(live)}))
		o.Keys, o.Importing = map[string]string{"p": "index"}, true
		if code == nil {
			o.Omitted = map[string]bool{"p[index=1]": true}
		}
		return o
	}
	run(t, f, at(nil, port(1, "a")), `capture live_only_change p[index=1] null->{"index":1,"profile":"a"}`)
	run(t, f, at([]value.Value{port(1, "a")}, port(1, "b")),
		`capture live_only_change p[index=1] {"index":1,"profile":"a"}->{"index":1,"profile":"b"}`)
}

func TestAdopted(t *testing.T) {
	read := obj(m{
		"id": str("1"), "name": str("a"), "none": null, "psk": secret("s"),
		"p": list(port(1, "a")), "d": obj(m{"start": num(1)}), "computed": obj(m{"x": num(1)}),
	})
	got := Adopted(addr, read, map[string]string{"p": "index"}, map[string]bool{"id": true, "computed": true})
	check(t, "records", records(got), `d.start {"":null} 1 true`, `name {"":null} "a" true`,
		`p[index=1].index {"":null} 1 true`, `p[index=1].profile {"":null} "a" true`, `psk {"":null} (sensitive) true`)
}

func TestPrune(t *testing.T) {
	f := &base.File{}
	f.Record("unifi_network.removed", "name", base.NotInState, str("a")) // import never applied
	f.Record("unifi_network.removed", "note", str("a"), null)            // capture never applied
	f.Record(addr, "p[index=1].profile", str("a"), str("b"))             // still pending
	f.Record(addr, "p[index=2].profile", str("a"), str("b"))             // element gone from state
	o := object(obj(m{"p": list(port(1, "a"))}), obj(m{}), obj(m{}))
	o.Keys = map[string]string{"p": "index"}
	Prune(f, []Object{o})
	if n := entries(t, f); n != 1 {
		t.Errorf("%d entries, want 1", n)
	}
}
