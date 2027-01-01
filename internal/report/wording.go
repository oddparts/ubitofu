// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package report

import (
	"unicode"
	"unicode/utf8"

	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/value"
)

const (
	info     = "info"
	warning  = "warning"
	blocking = "blocking"
)

// wording is what a reason code means to a person, and what they do about it.
type wording struct{ severity, message, next string }

// An Attention decision is always blocking, whatever its entry says.
var words = map[string]wording{
	merge.LiveChange: {info, "Changed in UniFi.", ""},
	merge.Conflict: {
		blocking, "The code and UniFi were both changed, to different values.",
		"Copy UniFi's value into the code, or set UniFi to the code's value, then run again.",
	},
	merge.UnknownCode: {
		blocking, "UniFi differs, and the code's value is computed, so ubitofu cannot settle it.",
		"Change the code so that it gives UniFi's value, or change it back in UniFi, then run again.",
	},
	merge.SecretWithheld: {warning, "UniFi did not return this secret, so it was not checked.", ""},
	merge.SecretChanged: {
		blocking, "This secret differs in UniFi. ubitofu never writes secrets into code.",
		"Put UniFi's secret where the code reads it (for a variable, TF_VAR_ and its name), or set UniFi back.",
	},
	merge.Unmanaged: {warning, "Changed in UniFi. The code does not set it and apply will not undo it, so it was not added.", ""},
	merge.Ignored:   {info, "Changed in UniFi. It is in ignore_changes, so it was left alone.", ""},
	merge.Reordered: {
		warning, "Moved to another position in UniFi. The code does not set its position and apply will not undo it, so it was not written.", "",
	},
	merge.Held: {info, "Changed in UniFi, but not written: this object has another item that needs you first.", ""},
	merge.UnstableKeys: {
		blocking, "Entries of this list cannot be told apart (a name or index is missing or repeated).",
		"Make them unique in UniFi and in the code, or edit the code by hand to match UniFi, then run again.",
	},
	merge.PendingCreate: {warning, "In the code but not in UniFi yet. The next tofu apply creates it.", ""},
	merge.PendingDelete: {warning, "Removed from the code but still in UniFi. The next tofu apply deletes it.", ""},
	merge.DeleteConflict: {
		blocking, "The code removes this object, but it has since been changed in UniFi.",
		"To delete it, undo the change in UniFi or delete it there. To keep it, put its block back in the code.",
	},
	merge.ForbiddenCreate: {
		blocking, "The code declares a device UniFi does not have. A device cannot be created, only adopted.",
		"Adopt the device in UniFi, or remove its block from the code, then run again.",
	},
	merge.ExistingCreate: {
		blocking, "UniFi may already know this client, and creating it would overwrite UniFi's settings for it.",
		"Add an import block with the client's MAC address as its id, then run again.",
	},
	merge.IDChanged: {
		blocking, "UniFi now holds this object under a new id, so nothing was deleted or added.",
		"Fix the import id by hand: run tofu state rm on the address, put the new id in its import block, then run again.",
	},
	merge.IDChangeAmbiguous: {
		blocking, "Objects of this type disappeared and appeared, and ubitofu cannot tell which replaced which.",
		"Match them by hand: for each object that only changed id, run tofu state rm and import the new id.",
	},
	merge.Deleted: {info, "Deleted in UniFi.", ""},
	merge.DeletionUnproven: {
		blocking, "OpenTofu cannot find this object, but UniFi's list does not confirm that it is gone.",
		"Run again. If it repeats, check in UniFi that it exists and that ubitofu's login can see it.",
	},
	// The message comes with the decision, and names the flag.
	merge.DeletionLimit: {blocking, "", "If the deletion is wrong, recreate the object in UniFi."},
	merge.DeletionWaits: {blocking, "Not deleted: UniFi's lists are incomplete, so more objects may be gone.", "Fix what the other items say about UniFi's lists, then run again."},
	merge.PlanStale: {
		blocking, "UniFi or the code has changed since the saved plan was made, so applying that plan could undo the change.",
		"Discard the plan. Capture what changed in UniFi, if anything, then make a new plan.",
	},
	merge.NewObject: {info, "New in UniFi.", ""},
}

// verb completes "Written to the code" for how far the run got.
func (r Report) verb() string {
	switch {
	case r.Err != nil:
		return "Not confirmed (the run failed)"
	case r.DryRun:
		return "Would be"
	}
	return ""
}

func done(verb, what string) string {
	switch verb {
	case "":
		return what + "."
	case "Would be":
		return "Would be " + lower(what) + "."
	}
	return verb + ": " + lower(what) + "."
}

func lower(s string) string {
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && size <= 1 {
		return s
	}
	return string(unicode.ToLower(r)) + s[size:]
}

func (i *item) word(d merge.Decision, verb string) {
	w, ok := words[d.Reason]
	if !ok {
		w = wording{warning, "ubitofu reported " + d.Reason + ".", ""}
	}
	i.Severity, i.Message, i.Next = w.severity, w.message, w.next
	switch d.Kind {
	case merge.Attention:
		i.Severity = blocking
	case merge.Capture:
		i.change = true
		what := "Written to the code"
		if d.New.Kind() == value.KindNull {
			what = "Removed from the code"
		}
		i.Message += " " + done(verb, what)
	case merge.Delete:
		i.change = true
		i.Message += " " + done(verb, "Removed from the code")
	case merge.Adopt:
		i.change = true
		i.Message += " " + done(verb, "Added to the code")
	}
	switch {
	case d.Reason == merge.Reordered && d.Type == "unifi_firewall_policy":
		i.Next = "To keep the order in the code, list the policies in a unifi_firewall_policy_order."
	case d.Message != "":
		i.Message = d.Message
		if d.Reason == merge.DeleteConflict {
			i.Next = "To keep it, remove any import block for it and run tofu state rm on the address, so that the next apply creates it again."
		}
	case d.Reason == merge.Deleted && d.Kind == merge.Attention:
		i.Message = "UniFi no longer lists this: it was deleted, or ubitofu's login cannot see it. ubitofu never removes this kind of object from the code by itself."
		i.Next = "If it was deleted, remove its block and any import block from the code, or recreate it in UniFi. If not, use a login that can see it."
	case d.ImportID != "" && d.Kind == merge.Attention:
		i.Message = "A new object in UniFi may be a managed one under a new id, so it was not added."
		i.Next = "See the items for the missing objects of this type."
	}
}
