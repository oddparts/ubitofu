// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package report

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/value"
)

// Limits on the human text, which ends up in terminals and commit messages.
const (
	shownItems = 50  // per section
	shownLines = 20  // of other lists
	shownValue = 100 // bytes of one value
	shownText  = 600 // bytes of one message
)

func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

func (r Report) summary(items []item) string {
	var need, changes int
	for _, i := range items {
		switch {
		case i.Severity == blocking:
			need++
		case i.change:
			changes++
		}
	}
	var parts []string
	if r.Err != nil {
		parts = append(parts, "The run failed")
	}
	if need > 0 {
		parts = append(parts, count(need, "item needs you", "items need you"))
	}
	if changes > 0 {
		verb := map[bool]string{false: "written to the code", true: "to write to the code"}[r.DryRun || r.Err != nil]
		parts = append(parts, count(changes, "change", "changes")+" "+verb)
	} else if slices.Contains(r.ChangedPaths, "ubitofu.base.json") {
		// It still has to be committed.
		verb := map[bool]string{false: "was updated", true: "needs updating"}[r.DryRun || r.Err != nil]
		parts = append(parts, "ubitofu.base.json "+verb)
	}
	if len(parts) > 0 {
		return strings.Join(parts, "; ") + "."
	}
	// Never read as "in sync" while something in UniFi is out of ubitofu's sight.
	var unseen []string
	if n := len(r.NotCovered.Gaps); n > 0 {
		unseen = append(unseen, count(n, "gap", "gaps"))
	}
	if n := len(r.NotCovered.NotChecked); n > 0 {
		unseen = append(unseen, strconv.Itoa(n)+" not checked")
	}
	if len(unseen) > 0 {
		return "Nothing to write and nothing needs you in what is covered (" + strings.Join(unseen, ", ") + ")."
	}
	return "Nothing to write and nothing needs you."
}

// Human renders the outcome for a person: what needs them comes first.
func (r Report) Human() []byte {
	items := r.items()
	var b bytes.Buffer
	fmt.Fprintln(&b, r.summary(items))
	if r.Err != nil {
		fmt.Fprintf(&b, "Error: %s\n", r.Err)
	}
	heading := "Written to the code"
	switch {
	case r.Err != nil:
		heading = "Changes not confirmed"
	case r.DryRun:
		heading = "Would be written to the code (dry run)"
	}
	var need, changes, notes []item
	for _, i := range items {
		switch {
		case i.Severity == blocking:
			need = append(need, i)
		case i.change:
			changes = append(changes, i)
		default:
			notes = append(notes, i)
		}
	}
	section(&b, "Needs you", need)
	section(&b, heading, changes)
	section(&b, "For your information", notes)
	r.files(&b)

	findings := r.findings()
	if len(findings) > 0 {
		n := map[string]int{}
		for _, f := range findings {
			n[f.Status]++
		}
		fmt.Fprintf(&b, "\nNot covered: %d not checked, %d gaps, %d not served, %d accepted. COVERAGE.md lists them.\n",
			n["not_checked"], n["gap"], n["not_served"], n["accepted"])
		for _, f := range findings[:min(n["not_checked"], shownLines)] {
			fmt.Fprintf(&b, "  not checked: %s %s: %s\n", f.Kind, f.Name, f.Detail)
		}
		if more := n["not_checked"] - shownLines; more > 0 {
			fmt.Fprintf(&b, "  ... and %d more not checked.\n", more)
		}
	}
	if r.CoverageChanged {
		verb := "was updated"
		if r.DryRun || r.Err != nil {
			verb = "would change"
		}
		fmt.Fprintf(&b, "\nCOVERAGE.md %s.\n", verb)
	}
	return b.Bytes()
}

// files lists what changed and what to do with it.
func (r Report) files(b *bytes.Buffer) {
	if len(r.ChangedPaths) == 0 {
		return
	}
	title, next := "Files changed", "Review and commit them before the next tofu apply."
	switch {
	case r.Err != nil:
		title, next = "Files that may have changed", "Check them with git diff."
	case r.DryRun:
		title, next = "Files that would change", "Run without --dry-run to write them."
	}
	paths := slices.Sorted(slices.Values(r.ChangedPaths))
	fmt.Fprintf(b, "\n%s:\n", title)
	for _, path := range paths[:min(len(paths), shownLines)] {
		fmt.Fprintf(b, "  %s\n", path)
	}
	if more := len(paths) - shownLines; more > 0 {
		fmt.Fprintf(b, "  ... and %d more.\n", more)
	}
	fmt.Fprintln(b, next)
}

// section writes the items under one heading for each object.
func section(b *bytes.Buffer, title string, items []item) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(b, "\n%s (%d):\n", title, len(items))
	last := ""
	for _, i := range items[:min(len(items), shownItems)] {
		object := i.address()
		switch {
		case i.ImportID == "" && object == "":
			object = i.Type
		case i.ImportID == "":
		case object == "":
			object = i.Type + " with id " + strconv.Quote(i.ImportID)
		default:
			object += " (new, id " + strconv.Quote(i.ImportID) + ")"
		}
		if i.Name != "" {
			object += " " + strconv.Quote(clip(i.Name, shownValue))
		}
		if i.File != "" {
			object += fmt.Sprintf(" (%s:%d)", i.File, i.Line)
		}
		if object != last {
			fmt.Fprintf(b, "  %s\n", object)
			last = object
		}
		text := clip(i.Message, shownText)
		if i.path != "" {
			text = clip(i.path, shownValue) + ": " + text
		}
		fmt.Fprintf(b, "    %s\n", text)
		if v := compared(i); v != "" {
			fmt.Fprintf(b, "      %s\n", v)
		}
		if i.Next != "" {
			fmt.Fprintf(b, "      To do: %s\n", i.Next)
		}
	}
	if len(items) <= shownItems {
		return
	}
	rest := map[string]int{}
	for _, i := range items[shownItems:] {
		rest[i.Reason]++
	}
	var reasons []string
	for _, reason := range slices.Sorted(maps.Keys(rest)) {
		reasons = append(reasons, fmt.Sprintf("%s %d", reason, rest[reason]))
	}
	fmt.Fprintf(b, "  ... and %d more (%s). --format json lists every one.\n", len(items)-shownItems, strings.Join(reasons, ", "))
}

// compared shows the two sides of a setting.
func compared(i item) string {
	if i.Old == nil {
		return ""
	}
	was := "Code had: "
	if i.Reason == merge.Unmanaged || i.Reason == merge.Reordered {
		was = "Was: "
	}
	return was + shown(i.old) + ". UniFi has: " + shown(i.new) + "."
}

func shown(v value.Value) string {
	switch v.Kind() {
	case value.KindNull:
		return "not set"
	case value.KindUnknown:
		return "not known"
	case value.KindSecret:
		return v.String()
	}
	s := v.String()
	// Value escapes <, > and & for HTML, which a terminal does not want.
	var plain any
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	if d.Decode(&plain) == nil {
		var b strings.Builder
		e := json.NewEncoder(&b)
		e.SetEscapeHTML(false)
		if e.Encode(plain) == nil {
			s = strings.TrimSuffix(b.String(), "\n")
		}
	}
	return clip(s, shownValue)
}

// clip cuts s to about n bytes, between characters.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "... (cut)"
}
