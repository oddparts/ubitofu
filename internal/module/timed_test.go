// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package module

import (
	"slices"
	"testing"
)

func TestTimed(t *testing.T) {
	m := load(t, map[string]string{"main.tf": `
locals {
  day   = formatdate("YYYYMMDD", plantimestamp())
  label = "home-${local.day}"
  site  = "home"
}
resource "x_a" "plain" {
  name = "a-${local.site}"
}
resource "x_a" "timed" {
  name = "${local.label}-${var.suffix}-${x_a.plain.name}-${data.x_b.b.id}"
  note = "a"
  port {
    name = local.day
  }
}
resource "x_a" "follows" {
  name = "b-${x_a.timed.name}"
  note = x_a.timed.note
}
resource "x_a" "each" {
  for_each = toset(var.names)
  name     = "${each.key}-${plantimestamp()}"
}
`})
	for _, tt := range []struct {
		address, setting string
		timed            bool
		reads            []string
	}{
		{"x_a.plain", "name", false, nil},
		{"x_a.timed", "name", true, []string{"data.x_b.b", "var.suffix", "x_a.plain"}},
		{"x_a.timed", "note", false, nil},
		{"x_a.timed", "port", true, nil},
		{"x_a.follows", "name", true, []string{"data.x_b.b", "var.suffix", "x_a.plain"}},
		{"x_a.follows", "note", false, []string{"x_a.timed"}},
		{`x_a.each["a"]`, "name", true, []string{"var.names"}},
		{"x_a.missing", "name", false, nil},
	} {
		reads, timed := m.Timed(tt.address, tt.setting)
		slices.Sort(reads)
		if timed != tt.timed || !slices.Equal(reads, tt.reads) {
			t.Errorf("%s.%s: %t %v", tt.address, tt.setting, timed, reads)
		}
	}
	if !SameButTime("home-20260731", "home-20260801") || SameButTime("home-20260731", "guest-20260731") {
		t.Error("only digits may differ")
	}
}
