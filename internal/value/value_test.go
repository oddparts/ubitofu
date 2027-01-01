// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package value

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"
)

const canary = "not-a-real-secret"

func str(s string) Value { return FromCty(cty.StringVal(s)) }

func num(s string) Value { return FromCty(cty.MustParseNumberVal(s)) }

type m = map[string]Value

func TestSecretNeverPrints(t *testing.T) {
	secret := Secret(str(canary))
	nested := Object(m{"name": str("lab"), "servers": List(Object(m{"key": secret})), "whole": Secret(List(str(canary)))})
	targets := []any{
		secret, &secret, nested, &nested,
		[]Value{secret},
		map[string]Value{"k": nested},
		struct{ V Value }{nested},
		// fmt cannot call methods on unexported fields; it prints their contents.
		struct{ v Value }{secret},
		struct{ v Value }{nested},
		secret.Elements(), nested.Members(),
	}
	leaks := []string{canary, hex.EncodeToString([]byte(canary)), strings.ToUpper(hex.EncodeToString([]byte(canary)))}

	var out []string
	for _, target := range targets {
		for _, verb := range "vsqxXdobBeEfFgGcUtTpw" {
			for _, flag := range []string{"", "+", "#", " "} {
				out = append(out, fmt.Sprintf("%"+flag+string(verb), target))
			}
		}
		out = append(out, fmt.Sprint(target), fmt.Sprintln(target), fmt.Errorf("%v", target).Error())
		encoded, err := json.Marshal(target)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(encoded))
	}
	out = append(out, secret.String(), secret.GoString())
	for _, s := range out {
		for _, leak := range leaks {
			if strings.Contains(s, leak) {
				t.Fatalf("secret printed: %s", s)
			}
		}
	}
}

func TestPrint(t *testing.T) {
	secret := Secret(str(canary))
	tests := []struct {
		v    Value
		want string
	}{
		{secret, "(sensitive)"},
		{Unknown(), "(unknown)"},
		{Null(), "null"},
		{str("a"), `"a"`},
		{num("9007199254740993"), "9007199254740993"},
		{num("1.50"), "1.5"},
		{FromCty(cty.False), "false"},
		{Object(m{"psk": secret, "n": List(num("1"), Unknown())}), `{"n":[1,"(unknown)"],"psk":"(sensitive)"}`},
	}
	for _, tt := range tests {
		if got := fmt.Sprintf("%v", tt.v); got != tt.want {
			t.Errorf("got %s, want %s", got, tt.want)
		}
	}
	if got, err := json.Marshal(secret); err != nil || string(got) != `"(sensitive)"` {
		t.Errorf("marshal: %s, %v", got, err)
	}
}

func TestSecretWithheldIsUnknown(t *testing.T) {
	withheld := map[string]Value{
		"null": Null(), "empty string": str(""), "unknown": Unknown(), "missing": {},
		"empty list": List(), "empty object": Object(nil), "partly unknown": List(str("a"), Unknown()),
	}
	for name, raw := range withheld {
		got := Secret(raw)
		if got.Kind() != KindUnknown {
			t.Errorf("%s: kind %v, want unknown", name, got.Kind())
		}
		for _, other := range []Value{Null(), str(""), Unknown(), got, Secret(str("a"))} {
			if Equal(got, other) || Equal(other, got) {
				t.Errorf("%s equals %v", name, other)
			}
			if d := append(Diff(got, other), Diff(other, got)...); d != nil {
				t.Errorf("%s differs from %v at %v", name, other, d)
			}
		}
	}
}

func TestEqual(t *testing.T) {
	tests := []struct {
		name string
		a, b Value
		want bool
	}{
		{"null", Null(), Null(), true},
		{"null and empty string", Null(), str(""), false},
		{"null and empty list", Null(), List(), false},
		{"null and false", Null(), FromCty(cty.False), false},
		{"unknown", Unknown(), Unknown(), false},
		{"unknown inside", List(Unknown()), List(Unknown()), false},
		{"1 and 1.0", num("1"), num("1.0"), true},
		{"built from int and text", FromCty(cty.NumberIntVal(1)), num("1.000"), true},
		{"large integers", num("9007199254740993"), num("9007199254740992"), false},
		{"beyond uint64", num("123456789012345678901234567890"), num("123456789012345678901234567890"), true},
		{"number and string", num("1"), str("1"), false},
		{"list order", List(str("a"), str("b")), List(str("b"), str("a")), false},
		{"missing and null member", Object(m{"a": Null()}), Object(nil), false},
		{"nested", Object(m{"a": List(num("2"))}), Object(m{"a": List(num("2.0"))}), true},
		{"secret", Secret(str("a")), Secret(str("a")), true},
		{"other secret", Secret(str("a")), Secret(str("b")), false},
		{"secret and plain", Secret(str("a")), str("a"), false},
		{"secret number", Secret(num("1")), Secret(num("1.0")), true},
		{"secret number and string", Secret(num("1")), Secret(str("1")), false},
		{"secret twice", Secret(Secret(str("a"))), Secret(str("a")), true},
		{"secrets inside a secret", Secret(List(Secret(str("a")))), Secret(List(Secret(str("b")))), false},
	}
	for _, tt := range tests {
		if got := Equal(tt.a, tt.b); got != tt.want {
			t.Errorf("%s: got %v", tt.name, got)
		}
	}
}

func TestDiff(t *testing.T) {
	base := Object(m{
		"name":    str("a"),
		"gone":    Null(),
		"vlan":    num("1"),
		"psk":     Secret(str("old")),
		"key":     Secret(str("k")),
		"servers": List(Object(m{"ip": str("x"), "secret": Unknown()})),
		"tags":    List(str("t")),
	})
	live := Object(m{
		"name":    str("b"),
		"added":   Null(),
		"vlan":    num("1.0"),
		"psk":     Secret(str("new")),
		"key":     Unknown(),
		"servers": List(Object(m{"ip": str("y"), "secret": Secret(str("s"))})),
		"tags":    List(),
	})
	want := []cty.Path{
		cty.GetAttrPath("added"),
		cty.GetAttrPath("gone"),
		cty.GetAttrPath("name"),
		cty.GetAttrPath("psk"),
		cty.GetAttrPath("servers").IndexInt(0).GetAttr("ip"),
		cty.GetAttrPath("tags"),
	}
	if got := Diff(base, live); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %#v\nwant %#v", got, want)
	}
	for _, psk := range []Value{Unknown(), Secret(str("s"))} {
		with := Object(m{"psk": psk})
		if got := append(Diff(Object(nil), with), Diff(with, Object(nil))...); got != nil {
			t.Errorf("a missing secret differs from %v: %#v", psk, got)
		}
	}
}

func TestCty(t *testing.T) {
	in := cty.ObjectVal(map[string]cty.Value{
		"s": cty.StringVal("a"), "n": cty.NullVal(cty.String), "e": cty.EmptyTupleVal,
		"l": cty.ListVal([]cty.Value{cty.NumberIntVal(1)}),
		"m": cty.MapVal(map[string]cty.Value{"k": cty.True}),
	})
	out, ok := FromCty(in).Cty()
	if !ok || !Equal(FromCty(out), FromCty(in)) {
		t.Errorf("round trip: %#v, %v", out, ok)
	}
	for _, v := range []Value{Unknown(), Secret(str("a")), List(Unknown()), Object(m{"k": Secret(str("a"))})} {
		if _, ok := v.Cty(); ok {
			t.Errorf("%v converted", v)
		}
	}
	if FromCty(cty.UnknownVal(cty.String)).Kind() != KindUnknown {
		t.Error("cty unknown is not Unknown")
	}
	if s, ok := str("x").Text(); !ok || s != "x" {
		t.Errorf("Text = %q, %v", s, ok)
	}
	for _, v := range []Value{Null(), Unknown(), num("1"), Secret(str("x"))} {
		if _, ok := v.Text(); ok {
			t.Errorf("%v returned text", v)
		}
	}
}
