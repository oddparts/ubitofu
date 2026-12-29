// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import "testing"

func TestSameKnown(t *testing.T) {
	type o = map[string]any
	for name, tc := range map[string]struct {
		before, after, unknown any
		want                   bool
	}{
		"unknown member":           {o{"on": false, "policy": nil}, o{"on": false}, o{"policy": true}, true},
		"change beside an unknown": {o{"on": false, "policy": nil}, o{"on": true}, o{"policy": true}, false},
		"changed object":           {o{"on": false}, o{"on": true}, nil, false},
		"unknown value":            {"a", nil, true, true},
		"removed value":            {"a", nil, nil, false},
	} {
		if got := sameKnown(tc.before, tc.after, tc.unknown); got != tc.want {
			t.Errorf("%s: sameKnown = %t, want %t", name, got, tc.want)
		}
	}
}
