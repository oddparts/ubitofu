// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package merge decides what happens to each object and setting. It reads and
// writes no files: the caller makes the edits and owns the base file.
package merge

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"oddparts.dev/ubitofu/internal/base"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

// Kind says what the caller does with a Decision.
type Kind int

const (
	Info      Kind = iota // report only
	Attention             // needs a person
	Capture               // set Path to New in the code; a Null New removes it
	Delete                // remove the resource and its import block
	Adopt                 // add the unmanaged object ImportID to the code
)

// Reason codes, which reports and the scripts that read them depend on.
const (
	LiveChange        = "live_only_change"
	Conflict          = "concurrent_value_conflict"
	UnknownCode       = "computed_or_unknown"
	SecretWithheld    = "secret_suppressed"
	SecretChanged     = "live_secret_change_uncapturable"
	Unmanaged         = "unmanaged_change"
	Ignored           = "ignored_change"
	Held              = "held_for_object"
	UnstableKeys      = "unstable_collection_identity"
	PendingCreate     = "pending_create"
	PendingDelete     = "pending_delete"
	DeleteConflict    = "delete_modify_conflict"
	ForbiddenCreate   = "forbidden_device_create"
	ExistingCreate    = "create_of_existing_object"
	IDChanged         = "controller_id_changed"
	IDChangeAmbiguous = "controller_id_change_ambiguous"
	Deleted           = "controller_resource_deleted"
	DeletionUnproven  = "stale_controller_observation"
	DeletionLimit     = "deletion_limit"
	DeletionWaits     = "deletion_waits"
	PlanStale         = "saved_plan_stale"
	NewObject         = "live_resource_new"
	Reordered         = "live_order_change" // found outside Decide
)

// The brake holds every deletion once this many are seen in one run, unless
// Input.DeletionLimit says otherwise.
const defaultDeletionLimit = 5

// Listing says whether the controller's list of the object's type holds it.
type Listing int

// The zero value proves nothing, so it never allows a deletion.
const (
	ListingIncomplete Listing = iota // failed, partial or not served
	Listed
	NotListed // a complete, successful listing lacks it
)

// Object is one managed object: a change from the plan plus what policy, the
// controller and the module say about it. Paths are those of Decision.Path.
type Object struct {
	tofu.Change
	Type        string
	Listing     Listing
	Key         string            // natural key within Type, "" if it cannot be read
	AskOnDelete bool              // the type is never deleted from the code
	NoCreate    bool              // tofu must not create the type
	Keys        map[string]string // block or set attribute, without selectors, to its element key
	Omitted     map[string]bool   // settings the code does not write, including all below them
	Unresolved  map[string]bool   // lists without an element key that hold a configured value only an apply gives
	Exists      bool              // UniFi has, or may have, the object a create would take over
	Unproven    map[string]bool   // secrets a pending import would write that may not be UniFi's
	Ignored     map[string]bool   // settings in ignore_changes; "" is all
}

// UnmanagedObject is a controller object that no resource or import block owns.
type UnmanagedObject struct {
	Type, ImportID, Key string
	Adopt               bool // policy allows adding it
}

// Input is everything one decision run looks at.
type Input struct {
	Objects     []Object
	Unmanaged   []UnmanagedObject
	Base        *base.File // only read; nil is empty
	AllowDelete []string
	// Released are deletions a person allowed for an earlier run that has not been
	// merged: past the limit, but not past an incomplete list or, unless it is in
	// AllowDelete too, a change to the code.
	Released []string
	// Unread is that UniFi failed to list a type the module manages.
	Unread bool
	// DeletionLimit is how many deletions the brake trips at; 0 is the default.
	DeletionLimit int
}

// Decision is what happens to one object or, with a Path such as
// port_override[index=3].name, one setting. Old is the code's value, New UniFi's.
type Decision struct {
	Kind     Kind
	Reason   string
	Address  string // "" for an unmanaged object
	Type     string
	ImportID string // only for an unmanaged object
	Path     string
	Old, New value.Value // never set for a secret that changed
	Message  string      // for a deletion that is held back
}

// Record is a setting whose code equals UniFi once the run's edits are made, to
// be passed to base.File.Record. Drop it if NeedsEdit and the edit is refused.
type Record struct {
	Address, Path string
	State, Live   value.Value
	NeedsEdit     bool
}

// Result is in a fixed order: decisions by address, type, import id and path.
type Result struct {
	Decisions []Decision
	Records   []Record
	Held      []string // for base.File.Held
}

// Decide decides every object on its own, so one never blocks another's edits;
// only the deletion limit looks across them.
//
// Settings are compared one by one and each problem is reported for its setting.
// An object with any setting that needs a person gets no edit at all: its other
// captures are reported as Held and made by the run after the problem is solved.
func Decide(in Input) Result {
	if in.Base == nil {
		in.Base = &base.File{}
	}
	var out Result
	objects := slices.Clone(in.Objects)
	slices.SortFunc(objects, func(a, b Object) int { return cmp.Compare(a.Address, b.Address) })
	rekeyed, rekeyedNew := idChanges(objects, in.Unmanaged)

	b := brake{managed: map[string]int{}, missing: map[string][]string{}, unread: in.Unread}
	for _, o := range objects {
		inState := !o.Importing && o.Base.Kind() != value.KindNull
		inCode := o.Desired.Kind() != value.KindNull
		gone := o.Live.Kind() == value.KindNull
		if inState && inCode {
			b.managed[o.Type]++
			if gone && rekeyed[o.Address] == "" {
				b.missing[o.Type] = append(b.missing[o.Type], o.Address)
				b.unread = b.unread || o.Listing != NotListed
			}
		}
		say := func(kind Kind, reason string) {
			out.Decisions = append(out.Decisions, Decision{Kind: kind, Reason: reason, Address: o.Address, Type: o.Type})
		}
		switch {
		case rekeyed[o.Address] != "":
			say(Attention, rekeyed[o.Address])
		case !inCode:
			// Code removes it. Nothing to do if UniFi already has.
			switch {
			case gone:
			case len(value.Diff(o.Base, o.Live)) > 0:
				say(Attention, DeleteConflict)
			default:
				say(Info, PendingDelete)
			}
		case gone && !inState:
			switch {
			case o.NoCreate:
				say(Attention, ForbiddenCreate)
			case o.Exists:
				say(Attention, ExistingCreate)
			default:
				say(Info, PendingCreate)
			}
		case gone && o.Listing != NotListed:
			say(Attention, DeletionUnproven)
		case gone && o.AskOnDelete:
			say(Attention, Deleted)
		case gone:
			if edited := (&merger{base: in.Base, o: o}).edited(place{ignored: o.Ignored[""]}, o.Base, o.Desired); len(edited) > 0 &&
				!slices.Contains(in.AllowDelete, o.Address) {
				say(Attention, DeleteConflict)
				out.Decisions[len(out.Decisions)-1].Message = fmt.Sprintf(
					"not deleted: it was deleted in UniFi, but the code changed since the last apply (%s). "+
						"To delete it anyway, rerun with --allow-delete %s.", strings.Join(edited, ", "), o.Address)
				continue
			}
			b.deleted = append(b.deleted, o)
		case inState && newID(o.Base, o.Live):
			say(Attention, IDChanged)
		default:
			merge(in.Base, o, &out)
		}
	}
	decisions, held := b.decide(in)
	out.Decisions, out.Held = append(out.Decisions, decisions...), held

	for _, u := range in.Unmanaged {
		d := Decision{Kind: Adopt, Reason: NewObject, Type: u.Type, ImportID: u.ImportID}
		if reason := rekeyedNew[[2]string{u.Type, u.ImportID}]; reason != "" {
			d.Kind, d.Reason = Attention, reason
		} else if !u.Adopt {
			continue
		}
		out.Decisions = append(out.Decisions, d)
	}
	slices.SortStableFunc(out.Decisions, func(a, b Decision) int {
		return cmp.Or(cmp.Compare(a.Address, b.Address), cmp.Compare(a.Type, b.Type),
			cmp.Compare(a.ImportID, b.ImportID), cmp.Compare(a.Path, b.Path))
	})
	return out
}

// brake holds deletions back. missing counts every object that state and code
// have and UniFi seems not to, whether or not it may be deleted: otherwise
// allowing one of five would release four that nobody named.
type brake struct {
	deleted []Object
	missing map[string][]string // addresses by type
	managed map[string]int      // by type
	unread  bool                // UniFi's lists do not show all that is missing
}

// decide also returns the addresses to hold until a person releases each: all
// that a tripped limit counted, confirmed or not, but for those deleted now.
func (b brake) decide(in Input) (out []Decision, held []string) {
	limit, total := cmp.Or(in.DeletionLimit, defaultDeletionLimit), 0
	for _, addresses := range b.missing {
		total += len(addresses)
	}
	for _, o := range b.deleted {
		d := Decision{Kind: Delete, Reason: Deleted, Address: o.Address, Type: o.Type}
		reason, why := DeletionLimit, ""
		allowed, released := slices.Contains(in.AllowDelete, o.Address), slices.Contains(in.Released, o.Address)
		switch {
		case allowed && !released, released && !b.unread:
		case released:
			reason, why = DeletionWaits, "UniFi's lists are incomplete, so an earlier release does not hold"
		case total >= limit:
			why = fmt.Sprintf("%d objects were deleted in UniFi, which is at or over the limit of %d", total, limit)
		case len(b.missing[o.Type]) == b.managed[o.Type]:
			why = fmt.Sprintf("every %s was deleted in UniFi (%d)", o.Type, b.managed[o.Type])
		case slices.Contains(in.Base.Held, o.Address):
			why = "it is one of several deletions held back together, and nobody has released it"
		case b.unread:
			reason, why = DeletionWaits, "UniFi's lists are incomplete, so more objects may be gone. The next complete run settles it"
		}
		if why != "" {
			d.Kind, d.Reason = Attention, reason
			d.Message = fmt.Sprintf("not deleted: %s. If that is right, rerun with --allow-delete %s.", why, o.Address)
		}
		out = append(out, d)
	}
	for typ, addresses := range b.missing {
		tripped := total >= limit || len(addresses) == b.managed[typ]
		for _, address := range addresses {
			deleted := slices.ContainsFunc(out, func(d Decision) bool { return d.Kind == Delete && d.Address == address })
			if !deleted && (tripped || slices.Contains(in.Base.Held, address)) {
				held = append(held, address)
			}
		}
	}
	slices.Sort(held)
	return out, held
}

// idChanges pairs objects UniFi lost with unmanaged ones of the same type and
// key: one object under a new id, which must not become a delete and an add.
func idChanges(objects []Object, unmanaged []UnmanagedObject) (old map[string]string, adopting map[[2]string]string) {
	type key struct{ typ, key string }
	gone, fresh := map[key][]string{}, map[key][]string{}
	for _, o := range objects {
		if !o.Importing && o.Base.Kind() != value.KindNull && o.Desired.Kind() != value.KindNull &&
			o.Live.Kind() == value.KindNull && o.Listing != Listed {
			gone[key{o.Type, o.Key}] = append(gone[key{o.Type, o.Key}], o.Address)
		}
	}
	for _, u := range unmanaged {
		fresh[key{u.Type, u.Key}] = append(fresh[key{u.Type, u.Key}], u.ImportID)
	}
	old, adopting = map[string]string{}, map[[2]string]string{}
	mark := func(g, f key, reason string) {
		for _, address := range gone[g] {
			old[address] = reason
		}
		for _, id := range fresh[f] {
			adopting[[2]string{f.typ, id}] = reason
		}
	}
	// A missing key could match anything of its type on the other side.
	for g := range gone {
		for f := range fresh {
			if g.typ == f.typ && (g.key == "" || f.key == "") {
				mark(g, f, IDChangeAmbiguous)
			}
		}
	}
	for k := range gone {
		switch {
		case k.key == "" || len(fresh[k]) == 0:
		case len(gone[k]) == 1 && len(fresh[k]) == 1:
			mark(k, k, IDChanged)
		default:
			mark(k, k, IDChangeAmbiguous)
		}
	}
	return old, adopting
}

// newID reports that the provider moved the address to another controller id.
func newID(state, live value.Value) bool {
	a, b := state.Members()["id"], live.Members()["id"]
	return a.Kind() == value.KindScalar && b.Kind() == value.KindScalar && !value.Equal(a, b)
}
