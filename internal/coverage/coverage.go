// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package coverage says what in UniFi the provider and ubitofu do not cover.
// A report holds field names, endpoints and types, never anything from a record's values.
package coverage

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"oddparts.dev/ubitofu/internal/controller"
	"oddparts.dev/ubitofu/internal/policy"
)

// Wire is, per resource type, dotted record paths the provider maps, without
// list indexes. unifi_setting's paths start with the section key.
type Wire map[string][]string

// endpoints are the collections only coverage cares about, and what they hold.
var endpoints = map[string]string{
	"rest/channelplan":                "channel plans",
	"rest/hotspot2conf":               "Hotspot 2.0 config",
	"v2/api/site/{site}/device-tags":  "device tags",
	"v2/api/site/{site}/trafficrules": "traffic rules",
}

// Endpoints is what New wants as the controller client's Extra, sorted.
func Endpoints() []string { return slices.Sorted(maps.Keys(endpoints)) }

// Finding is one line of a report.
type Finding struct {
	Kind   string // "endpoint", "field", "resource" or "section"
	Name   string
	Detail string
}

// Report is what is not covered, each list sorted.
type Report struct {
	Gaps       []Finding
	NotChecked []Finding
	NotServed  []Finding
	Accepted   []Finding
}

// Controller bookkeeping, not settings.
var bookkeeping = []string{"_id", "key", "site_id", "attr_hidden_id", "attr_no_delete", "attr_no_edit"}

var (
	secretName = regexp.MustCompile(`(?i)credential|private_key|passphrase|secret|token|password|api_key|psk|^x_`)
	fieldName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	hexID      = regexp.MustCompile(`^[0-9A-Fa-f]{12,}$`)
)

const (
	unmapped = "the provider does not map it"
	secret   = unmapped + " (looks like a secret)"
)

// printable keeps a key that is data, such as a MAC or an id, out of the report.
func printable(key string) string {
	if !fieldName.MatchString(key) || hexID.MatchString(key) {
		return "(not a field name)"
	}
	return key
}

// New reports on one read. wire is what the provider can set, readOnly what it
// only reads. An Endpoints entry that inv.Extra lacks is not checked.
func New(inv controller.Inventory, wire, readOnly Wire) Report {
	var r Report
	for typ := range wire {
		if _, ok := policy.For(typ); !ok {
			r.Gaps = append(r.Gaps, Finding{"resource", typ, "the provider has it; ubitofu does not"})
		}
	}
	for _, typ := range inv.NotServed {
		r.NotServed = append(r.NotServed, Finding{"resource", typ, "the controller does not serve it"})
	}
	for typ, why := range inv.Unread {
		r.NotChecked = append(r.NotChecked, Finding{"resource", typ, why})
	}
	for _, record := range inv.Records {
		r.record(record, wire[record.Type], readOnly[record.Type])
	}
	for endpoint, holds := range endpoints {
		c, listed := inv.Extra[endpoint]
		r.collection(endpoint, holds, c, listed)
	}
	for _, list := range []*[]Finding{&r.Gaps, &r.NotChecked, &r.NotServed, &r.Accepted} {
		slices.SortFunc(*list, func(a, b Finding) int {
			return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Detail, b.Detail))
		})
		*list = slices.Compact(*list)
	}
	// A field that is a secret in any record keeps only its flagged line.
	r.Gaps = slices.DeleteFunc(r.Gaps, func(f Finding) bool {
		return f.Detail == unmapped && slices.Contains(r.Gaps, Finding{f.Kind, f.Name, secret})
	})
	return r
}

func (r *Report) collection(endpoint, holds string, c controller.Collection, listed bool) {
	switch {
	case !listed || c.Err != nil:
		r.NotChecked = append(r.NotChecked, Finding{"endpoint", endpoint, holds + " were not read"})
	case c.NotServed:
		r.NotServed = append(r.NotServed, Finding{"endpoint", endpoint, "the controller does not serve it"})
	}
	for _, raw := range c.Records {
		var fields map[string]any
		switch {
		case json.Unmarshal(raw, &fields) != nil:
			r.NotChecked = append(r.NotChecked, Finding{"endpoint", endpoint, "a record could not be read"})
		case builtIn(fields):
			r.Accepted = append(r.Accepted, Finding{"endpoint", endpoint, "built-in " + holds + " cannot be managed"})
		default:
			r.Gaps = append(r.Gaps, Finding{"endpoint", endpoint, holds + " have no provider resource"})
		}
	}
}

func builtIn(fields map[string]any) bool {
	hidden, _ := fields["attr_hidden_id"].(string)
	return fields["attr_no_delete"] == true || hidden != ""
}

func (r *Report) record(record controller.Record, paths, readOnly []string) {
	var sections []map[string]any
	var fields map[string]any
	var err error
	if record.Type == "unifi_setting" {
		err = json.Unmarshal(record.Raw, &sections)
	} else {
		err = json.Unmarshal(record.Raw, &fields)
	}
	p, known := policy.For(record.Type)
	switch {
	case err != nil:
		r.NotChecked = append(r.NotChecked, Finding{"endpoint", record.Endpoint, "a record could not be read"})
		return
	case !known && builtIn(fields):
		r.Accepted = append(r.Accepted, Finding{"endpoint", record.Endpoint, "built-in objects cannot be managed"})
		return
	case !known:
		r.Gaps = append(r.Gaps, Finding{"endpoint", record.Endpoint, "holds objects no resource type models"})
		return
	case p.Adoption == policy.Never:
		r.Accepted = append(r.Accepted, Finding{"resource", record.Type, "ubitofu never adopts it"})
	case !p.Adoptable(fields):
		// Adoption refuses a user's firewall policy only for matching an application.
		if record.Type == "unifi_firewall_policy" && fields["predefined"] == false {
			r.Gaps = append(r.Gaps, Finding{
				"resource", record.Type, "the provider cannot express a policy that matches an application",
			})
		}
		if record.Type == "unifi_wan_sla" {
			r.Accepted = append(r.Accepted, Finding{
				"resource", record.Type, "a profile is as a gateway upgrade makes it, apart perhaps from its ping target",
			})
		}
		return
	}
	switch {
	case len(paths) == 0 && len(readOnly) == 0:
		r.NotChecked = append(r.NotChecked, Finding{"field", record.Type, "no map of the provider's fields"})
	case record.Type == "unifi_device":
		// A field list from stat/device would change with the device's state.
		r.NotChecked = append(r.NotChecked, Finding{
			"field", record.Type, record.Endpoint + " mixes settings with live statistics",
		})
	default:
		covered := coverageOf(paths, readOnly)
		if sections == nil {
			r.fields(record.Type+" ", "", fields, covered)
		}
		for _, section := range sections {
			r.section(section, covered)
		}
	}
}

// How far the provider covers a record path.
type reach int

const (
	members reach = iota // an object with mapped members
	settable
	readable
)

func coverageOf(paths, readOnly []string) map[string]reach {
	covered := map[string]reach{}
	for _, path := range slices.Concat(paths, readOnly) {
		for i := range len(path) {
			if path[i] == '.' {
				covered[path[:i]] = members
			}
		}
	}
	for _, path := range paths {
		if _, parent := covered[path]; !parent {
			covered[path] = settable
		}
	}
	// A read-only object with nothing settable inside is one line, not many.
	for _, path := range readOnly {
		under := func(p string) bool { return p == path || strings.HasPrefix(p, path+".") }
		if !slices.ContainsFunc(paths, under) {
			covered[path] = readable
		}
	}
	return covered
}

func (r *Report) section(fields map[string]any, covered map[string]reach) {
	key, _ := fields["key"].(string)
	name := printable(key)
	body := maps.Clone(fields)
	maps.DeleteFunc(body, func(k string, _ any) bool { return slices.Contains(bookkeeping, k) })
	_, mapped := covered[name]
	switch {
	case len(body) == 0:
	case strings.HasPrefix(name, "super_"):
		r.Accepted = append(r.Accepted, Finding{
			"section", name, "console-scope; a site-scoped unifi_setting cannot model it",
		})
	case mapped:
		r.fields("unifi_setting ", name+".", body, covered)
	default:
		r.Gaps = append(r.Gaps, Finding{"section", name, "the provider's unifi_setting lacks it"})
		for k, v := range body {
			if _, boolean := v.(bool); !boolean && secretName.MatchString(k) {
				r.Gaps = append(r.Gaps, Finding{"field", "unifi_setting " + name + "." + printable(k), secret})
			}
		}
	}
}

// fields walks an object and reports the members the provider does not map. It
// enters only objects with mapped members, so no other object's keys are printed.
func (r *Report) fields(typ, prefix string, value any, covered map[string]reach) {
	switch value := value.(type) {
	case []any:
		for _, element := range value {
			r.fields(typ, strings.TrimSuffix(prefix, ".")+"[].", element, covered)
		}
	case map[string]any:
		for key, member := range value {
			if prefix == "" && slices.Contains(bookkeeping, key) {
				continue
			}
			path := prefix + key
			how, ok := covered[strings.ReplaceAll(path, "[]", "")]
			switch {
			case !ok:
				detail := unmapped
				if _, boolean := member.(bool); !boolean && secretName.MatchString(key) {
					detail = secret
				}
				r.Gaps = append(r.Gaps, Finding{"field", typ + prefix + printable(key), detail})
			case how == members:
				r.fields(typ, path+".", member, covered)
			case how == readable:
				r.Accepted = append(r.Accepted, Finding{
					"field", typ + prefix + printable(key), "the provider reads it but cannot set it",
				})
			}
		}
	}
}

// The header's first lines are how an existing file is known to be ubitofu's.
const header = `# Provider coverage

Generated by ` + "`ubitofu`" + ` — do not edit; every run rewrites this file.
A new gap line appears when coverage changes; review and commit it once accepted.
Gaps close via provider PRs (settable attributes for real config,
computed + sensitive for controller internals), never via ignore lists.
`

// Markdown renders COVERAGE.md.
func (r Report) Markdown() []byte {
	var b strings.Builder
	b.WriteString(header)
	for _, part := range []struct {
		title    string
		findings []Finding
	}{{"Gaps", r.Gaps}, {"Not checked", r.NotChecked}, {"Not served", r.NotServed}, {"Accepted", r.Accepted}} {
		fmt.Fprintf(&b, "\n## %s\n\n", part.title)
		if len(part.findings) == 0 {
			b.WriteString("None.\n")
		}
		for _, f := range part.findings {
			fmt.Fprintf(&b, "- %s %s: %s\n", f.Kind, f.Name, f.Detail)
		}
	}
	return []byte(b.String())
}
