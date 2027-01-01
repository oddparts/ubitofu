// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/coverage"
	"oddparts.dev/ubitofu/internal/edit"
	"oddparts.dev/ubitofu/internal/merge"
	"oddparts.dev/ubitofu/internal/tofu"
	"oddparts.dev/ubitofu/internal/value"
)

var update = flag.Bool("update", false, "rewrite the golden files")

type m = map[string]value.Value

func str(s string) value.Value { return value.FromCty(cty.StringVal(s)) }

// sample has one of everything a run can report.
func sample() Report {
	d := func(kind merge.Kind, reason, address, path string, was, now value.Value) merge.Decision {
		return merge.Decision{Kind: kind, Reason: reason, Address: address, Path: path, Old: was, New: now}
	}
	var none value.Value
	limit := d(merge.Attention, merge.DeletionLimit, "unifi_wlan.gone", "", none, none)
	limit.Message = "not deleted: 5 objects were deleted in UniFi, which is at or over the limit of 5. " +
		"If that is right, rerun with --allow-delete unifi_wlan.gone."
	adopt := d(merge.Adopt, merge.NewObject, "unifi_network.guest", "", none, none)
	adopt.Type, adopt.ImportID = "unifi_network", "65aa"
	twin := d(merge.Attention, merge.IDChanged, "", "", none, none)
	twin.Type, twin.ImportID = "unifi_network", "65bb"
	unread := d(merge.Adopt, merge.NewObject, "", "", none, none)
	unread.Type, unread.ImportID = "unifi_wlan", "65cc"
	return Report{
		Changed: true, CoverageChanged: true,
		ChangedPaths: []string{"ubitofu.base.json", "main.tf"},
		Decisions: []merge.Decision{
			d(merge.Capture, merge.LiveChange, "unifi_network.lan", "name", str("lan"), str("<office>")),
			d(merge.Capture, merge.LiveChange, "unifi_network.lan", "dhcp.start", str("10.0.0.2"), value.Null()),
			d(merge.Attention, merge.Conflict, "unifi_device.sw", "port_override[index=3].name", str("a"), str("b")),
			d(merge.Info, merge.Held, "unifi_device.sw", `tags["a.b"]`, str("x"), str("y")),
			d(merge.Info, merge.SecretWithheld, "unifi_wlan.home", "passphrase", none, none),
			d(merge.Attention, merge.SecretChanged, "unifi_wlan.home", "radius_secret", none, none),
			d(merge.Info, merge.PendingCreate, "unifi_network.new", "", none, none),
			d(merge.Delete, merge.Deleted, "unifi_firewall_group.old", "", none, none),
			d(merge.Attention, merge.Deleted, "unifi_setting.site", "", none, none),
			d(merge.Delete, merge.Deleted, "unifi_dns_record.used", "", none, none),
			d(merge.Capture, merge.LiveChange, "unifi_port_profile.p", "name", str("p"), str("q")),
			d(merge.Capture, merge.LiveChange, "unifi_port_profile.p", "poe", str("off"), str("on")),
			limit, adopt, twin, unread,
		},
		Objects: map[string]Object{
			"unifi_network.lan":   {Name: str("LAN"), File: "main.tf", Line: 4},
			"unifi_network.guest": {Name: str("Guest"), File: "reconciled_new.tf", Line: 1},
		},
		Refused: []Refused{
			{Address: "unifi_dns_record.used", Refusal: edit.Refusal{File: "dns.tf", Line: 2, Why: "not deleted: still used."}},
			{Address: "unifi_port_profile.p", Path: "name", Refusal: edit.Refusal{
				File: "p.tf", Line: 7, Why: `not changed: the value is computed by an expression. Set it to "q" by hand, or change it back in UniFi.`,
			}},
			{Type: "unifi_wlan", ImportID: "65cc", Reason: ImportRefused, Refusal: edit.Refusal{Why: "the provider could not read it."}},
		},
		Variables: []Variable{{Address: "unifi_network.guest", Path: "secret", Name: "network_guest_secret"}},
		NotCovered: coverage.Report{
			Gaps:       []coverage.Finding{{Kind: "field", Name: "unifi_wlan z", Detail: "unmapped"}, {Kind: "field", Name: "unifi_wlan a", Detail: "unmapped"}},
			NotChecked: []coverage.Finding{{Kind: "endpoint", Name: "rest/channelplan", Detail: "channel plans were not read"}},
		},
	}
}

func render(t *testing.T, r Report) (string, string) {
	t.Helper()
	b, err := r.JSON()
	if err != nil {
		t.Fatal(err)
	}
	return string(r.Human()), string(b)
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs; got:\n%s", path, got)
	}
}

func indent(t *testing.T, doc string) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Indent(&b, []byte(doc), "", " "); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestGolden(t *testing.T) {
	human, doc := render(t, sample())
	golden(t, "run.txt", human)
	golden(t, "run.json", indent(t, doc))

	failed := Report{DryRun: true, Err: errors.New("GET rest/wlanconf: 503")}
	human, doc = render(t, failed)
	golden(t, "error.txt", human)
	golden(t, "error.json", indent(t, doc))
}

// Nothing to do is not "in sync" while something is uncovered.
func TestSummaryNamesGaps(t *testing.T) {
	gap := []coverage.Finding{{Kind: "field", Name: "unifi_wlan z"}}
	for want, r := range map[string]Report{
		"Nothing to write and nothing needs you.":                                           {},
		"Nothing to write and nothing needs you in what is covered (1 gap).":                {NotCovered: coverage.Report{Gaps: gap}},
		"Nothing to write and nothing needs you in what is covered (1 gap, 1 not checked).": {NotCovered: coverage.Report{Gaps: gap, NotChecked: gap}},
		"Nothing to write and nothing needs you in what is covered (1 not checked).":        {NotCovered: coverage.Report{NotChecked: gap}},
	} {
		if first, _, _ := strings.Cut(string(r.Human()), "\n"); first != want {
			t.Errorf("%q, want %q", first, want)
		}
	}
}

func TestDeterministic(t *testing.T) {
	human, doc := render(t, sample())
	r := sample()
	slices.Reverse(r.Decisions)
	slices.Reverse(r.Refused)
	slices.Reverse(r.ChangedPaths)
	slices.Reverse(r.NotCovered.Gaps)
	gotHuman, gotDoc := render(t, r)
	if gotHuman != human || gotDoc != doc {
		t.Errorf("output depends on input order:\n%s", gotHuman)
	}
}

func TestExit(t *testing.T) {
	change := merge.Decision{Kind: merge.Capture, Reason: merge.LiveChange, Address: "a.b"}
	person := merge.Decision{Kind: merge.Attention, Reason: merge.Conflict, Address: "a.c"}
	refused := []Refused{{Address: "a.b"}}
	for _, test := range []struct {
		name            string
		r               Report
		plain, detailed int
	}{
		{"nothing", Report{}, 0, 0},
		{"changes", Report{Changed: true, Decisions: []merge.Decision{change}}, 0, 4},
		{"base file only", Report{Changed: true}, 0, 4},
		{"only coverage", Report{CoverageChanged: true}, 0, 0},
		{"a person beats changes", Report{Changed: true, Decisions: []merge.Decision{change, person}}, 3, 3},
		{"refused edit", Report{Decisions: []merge.Decision{change}, Refused: refused}, 3, 3},
		{"variable", Report{Variables: []Variable{{Address: "a.b", Name: "v"}}}, 3, 3},
		{"error beats all", Report{Changed: true, Err: errors.New("x"), Decisions: []merge.Decision{person}}, 1, 1},
	} {
		if a, b := test.r.Exit(false), test.r.Exit(true); a != test.plain || b != test.detailed {
			t.Errorf("%s: exit %d and %d, want %d and %d", test.name, a, b, test.plain, test.detailed)
		}
	}
}

// The canary goes in as every kind of secret, through the merge and straight in.
func TestSecretsNeverPrinted(t *testing.T) {
	const canary = "canary-9f3a"
	s := value.Secret(str(canary))
	nested := value.Object(m{"k": value.List(value.Object(m{"name": str("n"), "psk": s}), s), "u": value.Unknown()})
	secrets := []value.Value{
		s, value.Secret(value.List(str(canary))), value.Secret(value.Object(m{canary: str(canary)})),
		value.List(s, value.Unknown()), nested,
	}
	side := func(v value.Value, extra string) value.Value {
		return value.Object(m{"name": str(extra), "x": v, "list": value.List(value.Object(m{"name": str("n"), "psk": v}))})
	}
	r := Report{Objects: map[string]Object{}}
	var objects []merge.Object
	for n, v := range secrets {
		address := "t.o" + strconv.Itoa(n)
		for i, sides := range [][3]value.Value{
			{side(s, "a"), side(v, "a"), side(value.Secret(str(canary+"2")), "b")},
			{side(v, "a"), side(v, "a"), side(v, "b")},
			{value.Null(), side(v, "a"), side(v, "a")},
		} {
			objects = append(objects, merge.Object{
				Change: tofu.Change{Address: address + strconv.Itoa(i), Base: sides[0], Desired: sides[1], Live: sides[2]},
				Keys:   map[string]string{"list": "name"},
			})
		}
		r.Objects[address] = Object{Name: v}
		r.Decisions = append(r.Decisions,
			merge.Decision{Kind: merge.Capture, Reason: merge.LiveChange, Address: address, Path: "p", Old: v, New: v},
			merge.Decision{Kind: merge.Attention, Reason: merge.Conflict, Address: address, Path: "q", Old: v, New: v})
		r.Refused = append(r.Refused, Refused{Address: address, Path: "p"})
		r.Variables = append(r.Variables, Variable{Address: address, Name: "n"})
	}
	r.Decisions = append(r.Decisions, merge.Decide(merge.Input{Objects: objects}).Decisions...)
	for _, v := range secrets {
		r.Objects["t.named"] = Object{Name: v}
		r.Decisions = append(r.Decisions, merge.Decision{Kind: merge.Capture, Reason: merge.LiveChange, Address: "t.named", Old: v, New: v})
	}
	human, doc := render(t, r)
	for _, out := range []string{human, doc} {
		if strings.Contains(out, canary) {
			t.Errorf("secret printed:\n%s", out)
		}
		if !strings.Contains(out, "(sensitive)") || !strings.Contains(out, "(unknown)") {
			t.Error("the values never reached the output, so the test proves nothing")
		}
	}
}

// Every reason the merge can give needs words for the person who reads it.
func TestEveryReasonHasWording(t *testing.T) {
	files, err := filepath.Glob("../merge/*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for name, object := range f.Scope.Objects {
			spec, ok := object.Decl.(*ast.ValueSpec)
			if !ok || object.Kind != ast.Con || !ast.IsExported(name) {
				continue
			}
			for i, n := range spec.Names {
				if n.Name != name || i >= len(spec.Values) {
					continue
				}
				literal, ok := spec.Values[i].(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING {
					continue
				}
				found++
				reason, _ := strconv.Unquote(literal.Value)
				if w, ok := words[reason]; !ok || w.message == "" && reason != merge.DeletionLimit {
					t.Errorf("merge.%s has no wording", name)
				}
				if words[reason].severity == blocking && words[reason].next == "" {
					t.Errorf("merge.%s needs a person and does not say what to do", name)
				}
			}
		}
	}
	if found != len(words) {
		t.Errorf("found %d reasons in merge, wording for %d", found, len(words))
	}
}

func TestPaths(t *testing.T) {
	for path, want := range map[string][]string{
		"name":                          {"name"},
		"port_override[index=3].name":   {"port_override", "index=3", "name"},
		`tags["a.b"]`:                   {"tags", "a.b"},
		`x[name="a]\"b"].y`:             {"x", `name="a]\"b"`, "y"},
		`["a b"].c`:                     {"a b", "c"},
		"list[index=1][index=2].member": {"list", "index=1", "index=2", "member"},
	} {
		if got := segments(path); !slices.Equal(got, want) {
			t.Errorf("segments(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestLargeRun(t *testing.T) {
	const n = 5000
	long := str(strings.Repeat("é", 10_000))
	var r Report
	for i := range n {
		kind, reason := merge.Capture, merge.LiveChange
		if i%2 == 0 {
			kind, reason = merge.Attention, merge.Conflict
		}
		r.Decisions = append(r.Decisions, merge.Decision{
			Kind: kind, Reason: reason, Address: fmt.Sprintf("t.o%04d", i), Path: "name", Old: long, New: long,
		})
		r.NotCovered.NotChecked = append(r.NotCovered.NotChecked, coverage.Finding{Name: strconv.Itoa(i)})
	}
	human, doc := render(t, r)
	// Linux refuses a longer argument, and the whole text becomes a commit message.
	if len(human) > 100_000 {
		t.Errorf("human output is %d bytes", len(human))
	}
	for _, want := range []string{"2500 items need you", "... and 2450 more (concurrent_value_conflict 2450)", "... and 4980 more not checked"} {
		if !strings.Contains(human, want) {
			t.Errorf("human output lacks %q", want)
		}
	}
	var d document
	if err := json.Unmarshal([]byte(doc), &d); err != nil {
		t.Fatal(err)
	}
	if len(d.Outcome.Items) != n || len(d.NotCovered) != n {
		t.Errorf("JSON has %d items and %d findings", len(d.Outcome.Items), len(d.NotCovered))
	}
}

func TestLower(t *testing.T) {
	for in, want := range map[string]string{
		"":                    "",
		"Written to the code": "written to the code",
		"already":             "already",
		"[bracket]":           "[bracket]",
		"1st":                 "1st",
		"Éclair":              "éclair",
	} {
		if got := lower(in); got != want {
			t.Errorf("lower(%q) = %q, want %q", in, got, want)
		}
	}
}
