// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package value holds the settings ubitofu compares. A secret can be compared
// but never read back or printed.
package value

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/zclconf/go-cty/cty"
)

// Kind says which sort of Value this is.
type Kind int

// The zero Value is Unknown, so a setting nobody filled in never reads as cleared.
const (
	KindUnknown Kind = iota
	KindNull
	KindScalar // string, number or bool
	KindList   // list, set or tuple
	KindObject // object or map
	KindSecret
)

// Value is an immutable setting. Compare with Equal, not ==.
type Value struct {
	kind    Kind
	scalar  cty.Value
	list    []Value
	members map[string]Value
	digest  [sha256.Size]byte // of a secret; the plain value is not kept
}

// digestKey is new in every process, so a digest cannot be checked against guesses.
var digestKey = func() []byte {
	key := make([]byte, sha256.Size)
	_, _ = rand.Read(key) // never fails
	return key
}()

// Null returns a setting that has no value.
func Null() Value { return Value{kind: KindNull} }

// Unknown returns a setting whose value cannot be seen.
func Unknown() Value { return Value{} }

// Secret hides v. A null or empty secret is Unknown: the controller withholds
// secrets from some logins, so it cannot be told apart from a cleared one.
func Secret(v Value) Value {
	switch v.kind {
	case KindUnknown, KindSecret:
		return v
	case KindNull:
		return Unknown()
	case KindScalar:
		if v.scalar.Type() == cty.String && v.scalar.AsString() == "" {
			return Unknown()
		}
	case KindList, KindObject:
		if len(v.list)+len(v.members) == 0 {
			return Unknown()
		}
	}
	if v.hasUnknown() {
		return Unknown()
	}
	mac := hmac.New(sha256.New, digestKey)
	_ = json.NewEncoder(mac).Encode(v.tagged()) // strings, slices and maps always encode
	s := Value{kind: KindSecret}
	mac.Sum(s.digest[:0])
	return s
}

// List returns a list, set or tuple of elements.
func List(elements ...Value) Value {
	return Value{kind: KindList, list: slices.Clone(elements)}
}

// Object returns an object or map.
func Object(members map[string]Value) Value {
	return Value{kind: KindObject, members: maps.Clone(members)}
}

// FromCty converts an unmarked value of a primitive or collection type.
func FromCty(v cty.Value) Value {
	switch {
	case !v.IsKnown():
		return Unknown()
	case v.IsNull():
		return Null()
	case v.Type().IsPrimitiveType():
		return Value{kind: KindScalar, scalar: v}
	case v.Type().IsObjectType() || v.Type().IsMapType():
		members := map[string]Value{}
		for name, member := range v.AsValueMap() {
			members[name] = FromCty(member)
		}
		return Value{kind: KindObject, members: members}
	}
	var elements []Value
	for _, element := range v.AsValueSlice() {
		elements = append(elements, FromCty(element))
	}
	return Value{kind: KindList, list: elements}
}

// Cty returns v for writing out. It reports false if v holds a secret or an
// unknown anywhere.
func (v Value) Cty() (cty.Value, bool) {
	switch v.kind {
	case KindNull:
		return cty.NullVal(cty.DynamicPseudoType), true
	case KindScalar:
		return v.scalar, true
	case KindList:
		elements := make([]cty.Value, len(v.list))
		for i, element := range v.list {
			c, ok := element.Cty()
			if !ok {
				return cty.NilVal, false
			}
			elements[i] = c
		}
		return cty.TupleVal(elements), true
	case KindObject:
		members := make(map[string]cty.Value, len(v.members))
		for name, member := range v.members {
			c, ok := member.Cty()
			if !ok {
				return cty.NilVal, false
			}
			members[name] = c
		}
		return cty.ObjectVal(members), true
	}
	return cty.NilVal, false
}

// Kind returns the sort of v.
func (v Value) Kind() Kind { return v.kind }

// Text returns v's string value, reporting false for anything else, secrets included.
func (v Value) Text() (string, bool) {
	if v.kind != KindScalar || v.scalar.Type() != cty.String {
		return "", false
	}
	return v.scalar.AsString(), true
}

// Elements returns the elements of a list, and nil for any other kind.
func (v Value) Elements() []Value { return slices.Clone(v.list) }

// Members returns the members of an object, and nil for any other kind.
func (v Value) Members() map[string]Value { return maps.Clone(v.members) }

func (v Value) hasUnknown() bool {
	unknown := func(v Value) bool { return v.hasUnknown() }
	return v.kind == KindUnknown || slices.ContainsFunc(v.list, unknown) ||
		slices.ContainsFunc(slices.Collect(maps.Values(v.members)), unknown)
}

const (
	redacted = "(sensitive)"
	unseen   = "(unknown)"
)

// plain is v as encoding/json input, with secrets redacted.
func (v Value) plain() any {
	switch v.kind {
	case KindNull:
		return nil
	case KindScalar:
		switch v.scalar.Type() {
		case cty.String:
			return v.scalar.AsString()
		case cty.Number:
			return json.Number(v.scalar.AsBigFloat().Text('f', -1))
		}
		return v.scalar.True()
	case KindList:
		out := make([]any, len(v.list))
		for i, element := range v.list {
			out[i] = element.plain()
		}
		return out
	case KindObject:
		out := make(map[string]any, len(v.members))
		for name, member := range v.members {
			out[name] = member.plain()
		}
		return out
	case KindSecret:
		return redacted
	}
	return unseen
}

// tagged is the digest input: unlike plain it keeps different secrets apart.
func (v Value) tagged() any {
	var body any
	switch v.kind {
	case KindList:
		out := make([]any, len(v.list))
		for i, element := range v.list {
			out[i] = element.tagged()
		}
		body = out
	case KindObject:
		out := make(map[string]any, len(v.members))
		for name, member := range v.members {
			out[name] = member.tagged()
		}
		body = out
	case KindSecret:
		body = v.digest
	default:
		body = v.plain()
	}
	return []any{v.kind, body}
}

// MarshalJSON implements json.Marshaler.
func (v Value) MarshalJSON() ([]byte, error) { return json.Marshal(v.plain()) }

// String returns v as JSON, or "(sensitive)" or "(unknown)".
func (v Value) String() string {
	switch v.kind {
	case KindSecret:
		return redacted
	case KindUnknown:
		return unseen
	}
	b, err := v.MarshalJSON()
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// GoString implements fmt.GoStringer.
func (v Value) GoString() string { return v.String() }

// Format implements fmt.Formatter, so no verb shows the fields.
func (v Value) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, v.String()) }
