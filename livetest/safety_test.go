// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

// groups is a module holding n firewall groups of the site, and nothing pending.
type groups struct {
	s     *Sandbox
	ui    *UI
	ids   []string
	at    []string // addresses
	noise map[string]Change
}

func newGroups(t *testing.T, n int) groups {
	t.Helper()
	c := controllers.Controller(t)
	g := groups{ui: newUI(t, c)}
	for i := 1; i <= n; i++ {
		g.ids = append(g.ids, idOf(firewallGroups.add(site{t, g.ui}, fmt.Sprintf("group-%d", i), i)))
	}
	g.s = newSandbox(t, c)
	_, g.noise = g.s.Adopt("reconcile")
	for _, id := range g.ids {
		at := g.s.Address(firewallGroups.typ, id)
		if at == "" {
			t.Fatalf("group %s was not taken:\n%s", id, g.s.code())
		}
		g.at = append(g.at, at)
	}
	return g
}

func (g groups) rename(t *testing.T, i int, name string) {
	t.Helper()
	g.ui.edit(t, firewallGroups.collection, g.ids[i], object{"name": name})
}

func TestTwoUIEditsWithNoApplyBetween(t *testing.T) {
	g := newGroups(t, 2)
	for _, name := range []string{"first-edit", "second-edit"} {
		g.rename(t, 0, name)
		g.s.Take("reconcile")
		g.s.Holds(g.at[0], says("name", name))
		g.s.Clean("after capturing "+name, g.noise)
	}
}

func TestUIEditWhileCodeWaitsToApply(t *testing.T) {
	g := newGroups(t, 2)
	g.s.codeEdit(`"10.0.1.1"`, `"10.0.1.50"`) // merged, not applied
	g.rename(t, 0, "ui-name")
	r := g.s.Take("reconcile")
	g.s.Holds(g.at[0], says("name", "ui-name"), `"10\.0\.1\.50"`)
	// Capture records and never acts: only the waiting code change is left.
	plan := g.s.Plan()
	maps.DeleteFunc(plan, func(address string, _ Change) bool { _, known := g.noise[address]; return known })
	if c, ok := plan[g.at[0]]; !ok || len(plan) != 1 || !slices.Equal(c.Attrs, []string{"members"}) {
		t.Errorf("plan after the capture, want only the members of %s: %v; report %s", g.at[0], plan, r.Raw)
	}

	// A second edit before the apply must still be seen as UniFi's alone.
	g.rename(t, 0, "ui-name-2")
	g.s.Take("reconcile")
	g.s.Holds(g.at[0], says("name", "ui-name-2"), `"10\.0\.1\.50"`)

	n := len(g.s.Provider.Requests(0))
	g.s.Apply()
	// Proof that the proxy sees writes when there are any.
	if len(writes(g.s.Provider.Requests(n))) == 0 {
		t.Error("the proxy recorded no write from an apply, so it proves nothing about reads")
	}
	g.s.Clean("after the apply", g.noise)
	before := g.s.code()
	g.s.Take("reconcile")
	if g.s.code() != before {
		t.Errorf("reconcile changed code after the apply:\n%s", g.s.code())
	}
}

func TestConflictBesideAnUnrelatedEdit(t *testing.T) {
	g := newGroups(t, 2)
	g.s.codeEdit(`"group-1"`, `"code-name"`)
	g.rename(t, 0, "ui-name")
	g.rename(t, 1, "other-edit")
	r := g.s.Run("reconcile")
	if r.Code != 3 || !has(r.reason("concurrent_value_conflict"), g.at[0]) {
		t.Errorf("exit %d, want 3 with a conflict on %s: %s", r.Code, g.at[0], r.Raw)
	}
	g.s.Holds(g.at[0], says("name", "code-name"))
	g.s.Holds(g.at[1], says("name", "other-edit"))
	if c, ok := g.s.Plan()[g.at[1]]; ok {
		t.Errorf("the captured edit still plans a change: %s", c)
	}
}

func TestCodeRemovesWhatTheUIChanged(t *testing.T) {
	g := newGroups(t, 2)
	block := g.s.Block(g.at[0])
	g.s.codeEdit(block, "")
	for name, content := range g.s.Files() {
		if cut := importBlock.ReplaceAllStringFunc(content, func(b string) string {
			if strings.Contains(b, g.ids[0]) {
				return ""
			}
			return b
		}); cut != content {
			g.s.write(name, cut)
		}
	}
	g.rename(t, 0, "changed-after-removal")
	r := g.s.Run("reconcile")
	if r.Code != 3 || !has(r.reason("delete_modify_conflict"), g.at[0]) {
		t.Errorf("exit %d, want 3 with delete_modify_conflict on %s: %s", r.Code, g.at[0], r.Raw)
	}
}

func TestBulkDeletionIsRefusedUntilReleased(t *testing.T) {
	g := newGroups(t, 6)
	for _, id := range g.ids[:5] {
		g.ui.remove(t, firewallGroups.collection, id)
	}
	before := g.s.code()
	r := g.s.Run("reconcile")
	if r.Code != 3 || len(r.reason("deletion_limit")) != 5 {
		t.Errorf("exit %d, want 3 with 5 deletion_limit items: %s", r.Code, r.Raw)
	}
	if g.s.code() != before {
		t.Errorf("a refused deletion changed the code:\n%s", g.s.code())
	}
	args := []string{"reconcile"}
	for _, at := range g.at[:5] {
		args = append(args, "--allow-delete", at)
	}
	g.s.Take(args...)
	for _, at := range g.at[:5] {
		if g.s.Block(at) != "" {
			t.Errorf("%s was released and is still there", at)
		}
	}
	g.s.Clean("after the released deletion", g.noise)
}

func TestDeletingEveryObjectOfATypeNeedsRelease(t *testing.T) {
	g := newGroups(t, 1)
	g.ui.remove(t, firewallGroups.collection, g.ids[0])
	r := g.s.Run("reconcile")
	if r.Code != 3 || !has(r.reason("deletion_limit"), g.at[0]) || g.s.Block(g.at[0]) == "" {
		t.Errorf("exit %d, want 3 and the block kept: %s", r.Code, r.Raw)
	}
	g.s.Take("reconcile", "--allow-delete", g.at[0])
	if g.s.Block(g.at[0]) != "" {
		t.Error("the released deletion was not made")
	}
	g.s.Clean("after the released deletion", g.noise)
}

func TestCollectionThatReadsBackEmptyDeletesNothing(t *testing.T) {
	g := newGroups(t, 3)
	empty := func([]byte) []byte { return []byte(`{"meta":{"rc":"ok"},"data":[]}`) }
	// The list and each object read empty, to ubitofu and to the provider.
	for _, suffix := range []string{"", "/" + g.ids[0], "/" + g.ids[1], "/" + g.ids[2]} {
		g.s.Ubitofu.Rewrite("/rest/firewallgroup"+suffix, empty)
		g.s.Provider.Rewrite("/rest/firewallgroup"+suffix, empty)
	}
	before := g.s.code()
	r := g.s.Run("reconcile")
	if g.s.code() != before {
		t.Errorf("exit %d; an empty answer must not delete: %s\n%s", r.Code, r.Raw, g.s.code())
	}
}

func TestDryRunReportsAndWritesNothing(t *testing.T) {
	g := newGroups(t, 2)
	g.rename(t, 0, "dry-edit")
	before := g.s.Files()
	r := g.s.Run("reconcile", "--dry-run", "--detailed-exitcode")
	if r.Code != 4 {
		t.Errorf("exit %d, want 4 for a pending capture: %s", r.Code, r.Raw)
	}
	g.s.Unchanged(before)
}

// takenWLAN is a module that took one WLAN over from UniFi.
func takenWLAN(t *testing.T) (s *Sandbox, ui *UI, taken Result, at, id string) {
	t.Helper()
	c := controllers.Controller(t)
	ui = newUI(t, c)
	wlan := wlans.add(site{t, ui}, "alpha-wlan", 1)
	s = newSandbox(t, c)
	s.Secrets["alpha"] = passphrase("alpha-wlan")
	taken, _ = s.Adopt("reconcile")
	if at = s.Address(wlans.typ, idOf(wlan)); at == "" {
		t.Fatalf("the WLAN was not taken:\n%s", scrub(s.code()))
	}
	return s, ui, taken, at, idOf(wlan)
}

// A new object that needs a secret names the variable to provide.
func TestNewWLANAsksForItsPassphrase(t *testing.T) {
	s, _, taken, at, _ := takenWLAN(t)
	s.Holds(at, `passphrase(_wo)?\s*=\s*var\.`)
	if !has(taken.reason("secret_variable_needed"), at) {
		t.Errorf("no variable was asked for: %s", scrub(string(taken.Raw)))
	}
}

// A secret changed in UniFi is reported and never written anywhere.
func secretChange(t *testing.T, s *Sandbox, ui *UI, at, id string) {
	t.Helper()
	changed := passphrase("changed-in-ui")
	ui.edit(t, wlans.collection, id, object{"x_passphrase": changed})
	code := s.code()
	r := s.Run("reconcile")
	if r.Code != 3 || !has(r.reason("live_secret_change_uncapturable"), at) {
		t.Errorf("exit %d, want 3 with the secret change on %s: %s", r.Code, at, scrub(string(r.Raw)))
	}
	if s.code() != code {
		t.Errorf("the code changed:\n%s", scrub(s.code()))
	}
	for name, content := range s.Files() {
		if strings.Contains(content, changed) {
			t.Errorf("%s holds the new passphrase", name)
		}
	}
	if strings.Contains(string(r.Raw)+r.Stderr, changed) {
		t.Error("ubitofu printed the new passphrase")
	}
}

func TestChangedSecretTheCodeSets(t *testing.T) {
	s, ui, _, at, id := takenWLAN(t)
	s.SetPassphrase(at, passphrase("alpha-wlan"))
	secretChange(t, s, ui, at, id)
}

// The code as generated sets no passphrase; a change must still not pass for "in sync".
func TestChangedSecretAfterTakeover(t *testing.T) {
	s, ui, _, at, id := takenWLAN(t)
	ui.edit(t, wlans.collection, id, object{"x_passphrase": passphrase("changed-in-ui")})
	r := s.Run("reconcile")
	if !has(r.reason("live_secret_change_uncapturable"), at) && !has(r.reason("secret_suppressed"), at) {
		t.Errorf("the run says nothing about the passphrase it cannot check: %s", scrub(string(r.Raw)))
	}
}
