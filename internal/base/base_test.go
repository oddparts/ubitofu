// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package base

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/value"
)

const canary = "not-a-real-secret"

func str(s string) value.Value { return value.FromCty(cty.StringVal(s)) }

func num(s string) value.Value { return value.FromCty(cty.MustParseNumberVal(s)) }

type obj = map[string]value.Value

func write(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), Name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func encode(t *testing.T, f *File) string {
	t.Helper()
	out, err := f.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestRoundTrip(t *testing.T) {
	values := map[string]value.Value{
		"big":     num("123456789012345678901234567890.000000000000000001"),
		"bool":    value.FromCty(cty.False),
		"empty":   value.List(),
		"nested":  value.Object(obj{"b": value.List(num("1"), str("1"), value.Null()), "a": value.Object(obj{})}),
		"null":    value.Null(),
		"number":  num("1"),
		"string":  str("1"),
		"unicode": str("<lab> & \"é\" ${x}\n"),
	}
	f := &File{}
	for name, v := range values {
		// state differs from every value, so each one is kept
		f.Record("unifi_network.lab", name, str("old"), v)
	}
	first := encode(t, f)
	loaded, err := Load(write(t, first))
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range values {
		if got := loaded.entries[setting{"unifi_network.lab", name}].Captured; !value.Equal(got, v) {
			t.Errorf("%s: got %v, want %v", name, got, v)
		}
	}
	if second := encode(t, loaded); second != first {
		t.Errorf("encoding a loaded file changed it:\n%s\n%s", first, second)
	}
}

func TestEncoding(t *testing.T) {
	f := &File{}
	f.Record("unifi_network.b", "name", value.Null(), str("lab"))
	f.Record("unifi_network.a", "vlan", num("1"), num("2"))
	f.Record("unifi_network.a", "name", str("x"), str("y"))
	want := `{
  "version": 1,
  "entries": [
    {
      "address": "unifi_network.a",
      "path": "name",
      "was": "x",
      "captured": "y"
    },
    {
      "address": "unifi_network.a",
      "path": "vlan",
      "was": 1,
      "captured": 2
    },
    {
      "address": "unifi_network.b",
      "path": "name",
      "was": null,
      "captured": "lab"
    }
  ]
}
`
	if got := encode(t, f); got != want {
		t.Errorf("got:\n%s", got)
	}
	loaded, err := Load(write(t, want))
	if err != nil || encode(t, loaded) != want {
		t.Errorf("reloaded: %v", err)
	}
}

func TestAdopted(t *testing.T) {
	f := &File{}
	f.Record("a.b", "name", NotInState, str("x"))
	f.Record("a.b", "note", NotInState, value.Null()) // implied, so not written
	f.Adopt("a.b", []string{"servers", "id"})
	first := encode(t, f)
	loaded, err := Load(write(t, first))
	if err != nil || encode(t, loaded) != first || strings.Contains(first, "was") || strings.Contains(first, "note") {
		t.Fatalf("%v\n%s", err, first)
	}
	for path, want := range map[string]bool{"note": true, "id": false, "servers[0]": false, "servers_v6": true} {
		if got := loaded.Absent("a.b", path); got != want {
			t.Errorf("%s: absent %t", path, got)
		}
	}
	if loaded.Absent("a.c", "note") {
		t.Error("a hand-written import says nothing of what UniFi lacked")
	}
	// A setting that UniFi clears after the adoption is no longer the captured one.
	loaded.Record("a.b", "name", NotInState, value.Null())
	if from, _ := loaded.Base("a.b", "name", value.Unknown(), NotInState, str("y")); !loaded.Absent("a.b", "name") || !value.Equal(from, NotInState) {
		t.Errorf("base %v", from)
	}
	// An import that was applied is over, whatever state holds.
	f.PruneAdopted(func(string) bool { return false })
	if f.Absent("a.b", "note") {
		t.Error("kept")
	}
}

func TestLoad(t *testing.T) {
	f, err := Load(filepath.Join(t.TempDir(), Name))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := encode(t, f), "{\n  \"version\": 1,\n  \"entries\": []\n}\n"; got != want {
		t.Errorf("missing file: got %q", got)
	}
	legacy, err := Load(write(t, `{"version":1,"provider":"0.119.0","entries":[]}`))
	if err != nil {
		t.Fatalf("legacy provider field: %v", err)
	}
	if got := encode(t, legacy); strings.Contains(got, "provider") {
		t.Errorf("legacy provider field re-encoded: %s", got)
	}

	entry := `{"address":"unifi_network.a","path":"name","was":null,"captured":"` + canary + `"}`
	file := func(entries string) string { return `{"version":1,"entries":[` + entries + `]}` }
	with := func(from, to string) string { return file(strings.Replace(entry, from, to, 1)) }
	for name, content := range map[string]string{
		"bad JSON":            file(entry) + "x",
		"conflict markers":    "<<<<<<< ours\n" + file(entry),
		"unknown version":     `{"version":2,"entries":[]}`,
		"no version":          `{"entries":[]}`,
		"unknown field":       `{"version":1,"extra":"` + canary + `","entries":[]}`,
		"duplicate field":     `{"version":1,"entries":[` + entry + `],"entries":[]}`,
		"wrong case":          with(`"captured"`, `"Captured"`),
		"unknown entry field": with(`{`, `{"extra":1,`),
		"duplicate entry":     file(entry + "," + entry),
		"no captured":         with(`,"captured":"`+canary+`"`, ""),
		"no address":          with(`"unifi_network.a"`, `""`),
		"wrong type":          with(`"name"`, `7`),
	} {
		path := write(t, content)
		_, err := Load(path)
		if err == nil {
			t.Errorf("%s: loaded", name)
			continue
		}
		if msg := err.Error(); !strings.Contains(msg, path) || strings.Contains(msg, canary) {
			t.Errorf("%s: %s", name, msg)
		}
		if name == "unknown entry field" || name == "duplicate entry" {
			if !strings.Contains(err.Error(), "unifi_network.a") {
				t.Errorf("%s: no address in %s", name, err)
			}
		}
	}
}

func TestSecretAndUnknownNeverStored(t *testing.T) {
	secret := value.Secret(str(canary))
	f := &File{}
	for _, v := range []value.Value{
		secret,
		value.Unknown(),
		value.Object(obj{"servers": value.List(secret)}),
		value.List(str("a"), value.Unknown()),
	} {
		f.Record("unifi_wlan.a", "x", str("old"), v)
		f.Record("unifi_wlan.a", "x", v, str("new"))
	}
	if got := encode(t, f); strings.Contains(got, canary) || strings.Contains(got, "address") {
		t.Errorf("stored:\n%s", got)
	}
}

func TestUnknownStateIsNotApplied(t *testing.T) {
	f := &File{}
	f.Record("a.b", "p", str("A"), str("B"))
	got, conflict := f.Base("a.b", "p", str("B"), value.Unknown(), str("C"))
	if !value.Equal(got, str("B")) || conflict {
		t.Errorf("got %v, %v", got, conflict)
	}
	values := func(code, state value.Value) func(string, string) (value.Value, value.Value, bool) {
		return func(string, string) (value.Value, value.Value, bool) { return code, state, true }
	}
	f.Prune(values(str("B"), value.Unknown()))
	if len(f.entries) != 1 {
		t.Error("pruned on unknown state")
	}
	f.Prune(values(str("B"), str("C")))
	if len(f.entries) != 1 {
		t.Error("pruned although the state holds neither the capture nor the code")
	}
	f.Prune(values(str("B"), str("B")))
	if len(f.entries) != 0 {
		t.Error("applied entry kept")
	}
}

// Applied, but the entry is still in the file: a later code change is no conflict.
func TestAppliedEntryIsSpent(t *testing.T) {
	f := &File{}
	f.Record("a.b", "p", str("A"), str("B"))
	if from, conflict := f.Base("a.b", "p", str("C"), str("B"), str("B")); conflict || !value.Equal(from, str("B")) {
		t.Errorf("base %v, conflict %t", from, conflict)
	}
}

func TestRevertLeavesNoEntry(t *testing.T) {
	f := &File{}
	f.Record("a.b", "p", str("A"), str("B"))
	f.Record("a.b", "p", str("A"), str("A"))
	// With nothing pending, a later hand edit is an ordinary code change.
	if got, conflict := f.Base("a.b", "p", str("C"), str("A"), str("A")); !value.Equal(got, str("A")) || conflict {
		t.Errorf("got %v, %v", got, conflict)
	}
}

func TestRecordReplacesParts(t *testing.T) {
	f := &File{}
	for _, path := range []string{"p.name", "p[k=1].x", "pp", "q.p"} {
		f.Record("a.b", path, str("A"), str("B"))
	}
	f.Record("a.c", "p.name", str("A"), str("B"))
	f.Record("a.b", "p", str("A"), value.Unknown()) // stores nothing, so replaces nothing
	if len(f.entries) != 5 {
		t.Fatalf("%d entries, want 5", len(f.entries))
	}
	f.Record("a.b", "p", str("A"), str("B"))
	for k, want := range map[setting]bool{
		{"a.b", "p"}: true, {"a.b", "pp"}: true, {"a.b", "q.p"}: true, {"a.c", "p.name"}: true,
		{"a.b", "p.name"}: false, {"a.b", "p[k=1].x"}: false,
	} {
		if _, ok := f.entries[k]; ok != want {
			t.Errorf("%v: kept %v", k, ok)
		}
	}
}

// A refresh can store a UniFi edit made after the capture. Only the entry then
// still shows that the code never held it.
func TestRefreshedStateIsNotApplied(t *testing.T) {
	f := &File{}
	f.Record("a.b", "p", str("A"), str("B"))
	for _, code := range []string{"B", "D"} {
		if _, conflict := f.Base("a.b", "p", str(code), str("C"), str("C")); !conflict {
			t.Errorf("code %s: UniFi's C would be overwritten", code)
		}
	}
	// A later code change that was applied leaves nothing to settle.
	if from, conflict := f.Base("a.b", "p", str("D"), str("D"), str("E")); conflict || !value.Equal(from, str("D")) {
		t.Errorf("base %v, conflict %t", from, conflict)
	}
}
