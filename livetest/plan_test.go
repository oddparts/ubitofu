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

func TestWithPassphraseDropsTheWriteOnlyForm(t *testing.T) {
	block := "resource \"unifi_wlan\" \"lab\" {\n  name = \"lab\"\n  passphrase_wo         = var.wlan_lab_psk\n  passphrase_wo_version = 1\n  site = \"default\"\n}"
	want := "resource \"unifi_wlan\" \"lab\" {\n  name = \"lab\"\n  site = \"default\"\n  passphrase = var.livetest_passphrase\n}"
	if got := withPassphrase(block); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
