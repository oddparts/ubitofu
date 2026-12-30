// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// report is what the recipe reads of ubitofu's JSON.
type report struct {
	Outcome struct {
		Summary string `json:"summary"`
		Items   []item `json:"items"`
		Payload struct {
			ChangedPaths []string `json:"changed_paths"`
		} `json:"payload"`
	} `json:"outcome"`
}

type item struct {
	Severity string          `json:"severity"`
	Reason   string          `json:"reason_code"`
	Address  string          `json:"address"`
	Type     string          `json:"type"`
	ImportID string          `json:"import_id"`
	Name     string          `json:"name"`
	Paths    [][]string      `json:"attribute_paths"`
	Old      json.RawMessage `json:"old"`
	New      json.RawMessage `json:"new"`
	Message  string          `json:"message"`
	Next     string          `json:"next"`
}

func (i item) subject() string {
	s := i.Address
	if s == "" {
		s = strings.TrimSpace(i.Type + " " + i.ImportID)
	}
	for _, path := range i.Paths {
		s += " " + strings.Join(path, ".")
	}
	return s
}

func (r report) attention() []item {
	var out []item
	for _, i := range r.Outcome.Items {
		if i.Severity == "blocking" {
			out = append(out, i)
		}
	}
	return out
}

// captured are the top-level settings written to the code, by address.
func (r report) captured() map[string][]string {
	out := map[string][]string{}
	for _, i := range r.Outcome.Items {
		if i.Reason == "live_only_change" && len(i.Paths) > 0 {
			out[i.Address] = append(out[i.Address], i.Paths[0][0])
		}
	}
	return out
}

// title names what is deleted, which a reader must not miss.
func (r report) title(upkeep bool) string {
	var deleted []string
	for _, i := range r.Outcome.Items {
		if i.Reason == "controller_resource_deleted" && i.Severity != "blocking" {
			deleted = append(deleted, i.Address)
		}
	}
	switch {
	case upkeep:
		return "ubitofu: update the record of captures"
	case len(deleted) == 0:
		return "ubitofu: capture UniFi changes"
	case len(deleted) > 3:
		return fmt.Sprintf("ubitofu: capture UniFi changes, delete %s and %d more", strings.Join(deleted[:3], ", "), len(deleted)-3)
	}
	return "ubitofu: capture UniFi changes, delete " + strings.Join(deleted, ", ")
}

// bodyLimit is under what both forges accept.
const bodyLimit = 60000

// body is the pull request's text. Everything from UniFi is inside a code block,
// where it can neither format the page nor notify anyone.
func (r report) body(reasons []string) string {
	var head, text strings.Builder
	head.WriteString("Captured from the UniFi controller by ubitofu.\n")
	if len(reasons) > 0 {
		head.WriteString("\n**Not merged automatically:**\n\n")
		for _, reason := range reasons {
			head.WriteString("- `" + strings.ReplaceAll(reason, "`", "'") + "`\n")
		}
	}
	section := func(title string, blocking bool, line func(item)) {
		n := 0
		for _, i := range r.Outcome.Items {
			if (i.Severity == "blocking") == blocking {
				if n++; n == 1 {
					text.WriteString(title + "\n")
				}
				line(i)
			}
		}
	}
	section("NEEDS YOU", true, func(i item) {
		fmt.Fprintf(&text, "  %s (%s)\n    %s\n", i.subject(), i.Name, i.Message)
		if i.Next != "" {
			fmt.Fprintf(&text, "    %s\n", i.Next)
		}
	})
	section("REPORT", false, func(i item) {
		fmt.Fprintf(&text, "  %s: %s", i.subject(), i.Message)
		if len(i.Old)+len(i.New) > 0 {
			fmt.Fprintf(&text, " %s -> %s", i.Old, i.New)
		}
		text.WriteString("\n")
	})
	report := text.String()
	if len(report) > bodyLimit {
		cut := bodyLimit
		for !utf8.RuneStart(report[cut]) {
			cut--
		}
		report = report[:cut] + "\n(cut short; the run's log has the rest)\n"
	}
	fence := "```"
	for strings.Contains(report, fence) {
		fence += "`"
	}
	return head.String() + "\n" + r.Outcome.Summary + "\n\n" + fence + "text\n" + report + fence + "\n"
}
