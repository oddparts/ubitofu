// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"oddparts.dev/unifi-containers/testkit"
)

// generate on a site with one of everything, settings and site included, through
// the provider's -generate-config-out; then an empty plan and nothing to reconcile.
func TestGenerate(t *testing.T) {
	c := controllers.Controller(t)
	ui := newUI(t, c)
	seeded := map[string]string{} // by type, the import id
	for i, k := range allKinds {
		t.Run("seed_"+k.typ, func(t *testing.T) {
			seeded[k.typ] = k.importID(k.add(site{t, ui}, "alpha-"+kebab(k), i+1))
		})
	}
	s := newSandbox(t, c)
	s.Secrets["alpha"] = passphrase("alpha-" + kebab(wlans))

	r, noise := s.Adopt("generate")
	for typ, id := range seeded {
		if s.Address(typ, id) == "" {
			t.Errorf("generate did not take the %s", typ)
		}
	}
	for _, typ := range []string{"unifi_setting", "unifi_site"} {
		if !slices.ContainsFunc(r.reason("live_resource_new"), func(i Item) bool { return i.Type == typ }) {
			t.Errorf("generate did not take %s", typ)
		}
	}
	for _, i := range r.reason("import_refused") {
		t.Errorf("refused: %s %s: %s", i.Type, i.ImportID, i.Message)
	}

	dry := s.Take("reconcile", "--dry-run", "--detailed-exitcode")
	if dry.Outcome.Changed {
		t.Errorf("reconcile would change the generated code: %s", scrub(string(dry.Raw)))
	}
	s.Settle()
	before := s.Files()
	s.Take("reconcile")
	s.Unchanged(before)
	s.Clean("after reconcile", noise)
}

// One object the provider cannot read is listed and does not stop the others.
func TestRefusedImport(t *testing.T) {
	c := controllers.Controller(t)
	on := site{t, newUI(t, c)}
	one, two := firewallGroups.add(on, "alpha-group", 1), firewallGroups.add(on, "bravo-group", 2)
	s := newSandbox(t, c)
	// Only ubitofu's listing holds the third group, as if it were deleted before the import.
	const ghost = "0123456789abcdef01234567"
	s.Ubitofu.Rewrite("/rest/firewallgroup", func(body []byte) []byte {
		var doc struct {
			Meta object   `json:"meta"`
			Data []object `json:"data"`
		}
		if json.Unmarshal(body, &doc) != nil {
			return body
		}
		doc.Data = append(doc.Data, object{"_id": ghost, "name": "ghost", "group_type": "address-group", "group_members": []any{}})
		out, err := json.Marshal(doc)
		if err != nil {
			return body
		}
		return out
	})
	r := s.Run("generate")
	s.supply()
	refused := r.reason("import_refused")
	if r.Code != 3 || len(refused) != 1 || refused[0].ImportID != ghost {
		t.Errorf("exit %d, want 3 with only the ghost refused: %s", r.Code, scrub(string(r.Raw)))
	}
	for _, o := range []object{one, two} {
		if s.Address(firewallGroups.typ, idOf(o)) == "" {
			t.Errorf("a good group was not taken:\n%s", scrub(s.code()))
		}
	}
	s.Ubitofu.Rewrite("/rest/firewallgroup", func(body []byte) []byte { return body })
	s.Apply()
	s.Clean("after applying the imports", nil)
}

// A view-only account reconciles, and what it is not shown is not blanked.
func TestViewOnlyLogin(t *testing.T) {
	c := controllers.Controller(t)
	ui := newUI(t, c)
	on := site{t, ui}
	group := firewallGroups.add(on, "alpha-group", 1)
	wlan := wlans.add(on, "alpha-wlan", 1)
	s := newSandbox(t, c)
	s.Secrets["alpha"] = passphrase("alpha-wlan")
	// Not generate: it takes every site, and this login sees only its own.
	_, noise := s.Adopt("reconcile")
	wlanAt := s.Address(wlans.typ, idOf(wlan))

	s.SetPassphrase(wlanAt, passphrase("alpha-wlan"))
	wlanCode := s.Block(wlanAt)

	name, password := "viewer-"+c.Site, "livetest-viewer-password-1"
	mask(password)
	as := *c
	if c.APIKey == "" {
		ui.call(t, http.MethodPost, "cmd/sitemgr", object{
			"cmd": "create-admin", "name": name, "x_password": password, "email": name + "@example.test",
			"role": "readonly", "requires_new_password": false,
		})
		as.Username, as.Password = name, password
	} else {
		as.APIKey = viewOnlyKey(t, c, name, password)
	}
	viewer := newUI(t, &as)
	// Proof that the account cannot write.
	status, raw, err := viewer.send(t.Context(), http.MethodPost, viewer.path("rest/firewallgroup"),
		firewallGroups.create(on, "viewer-write", 9)) // valid, so that only the rights can refuse it
	if err != nil || status != http.StatusForbidden && !strings.Contains(string(raw), "api.err.NoPermission") {
		t.Fatalf("the write was not refused for want of permission: HTTP %d %v %s", status, err, scrub(string(raw)))
	}
	for _, o := range ui.call(t, http.MethodGet, firewallGroups.collection, nil) {
		if o["name"] == "viewer-write" {
			t.Fatal("the view-only account could write")
		}
	}
	for _, o := range viewer.call(t, http.MethodGet, "rest/wlanconf", nil) {
		_, shown := o["x_passphrase"]
		t.Logf("the view-only account is shown the WLAN passphrase: %t", shown)
	}

	s.C = &as // on a console, login then takes the view-only key
	s.login(as.Username, as.Password)
	s.Settle()
	before := s.Files()
	s.Take("reconcile")
	s.Unchanged(before)
	s.Clean("with the view-only login", noise)

	patch, want := renamed(7)
	ui.edit(t, firewallGroups.collection, idOf(group), patch)
	s.Take("reconcile")
	s.Holds(s.Address(firewallGroups.typ, idOf(group)), want...)
	if s.Block(wlanAt) != wlanCode {
		t.Errorf("the WLAN's code changed:\n%s", scrub(s.Block(wlanAt)))
	}
	s.Clean("after the view-only capture", noise)
}

// viewOnlyKey returns a view-only console administrator's API key. Only a super
// administrator can mint one, and Network caches a used key's rights: mint, demote, then use.
func viewOnlyKey(t *testing.T, c *testkit.Controller, name, password string) string {
	t.Helper()
	login := func(username, password string) *UI {
		as := *c
		as.Username, as.Password, as.APIKey = username, password, ""
		u := newUI(t, &as)
		u.base = c.RootURL // the users API is the console's, not Network's
		return u
	}
	users := func(u *UI, method, path string, body object) object {
		status, raw, err := u.send(t.Context(), method, "proxy/users/api/v2/"+path, body)
		var answer struct {
			CodeS string
			Data  any
		}
		if err == nil {
			err = json.Unmarshal(raw, &answer)
		}
		// Not the body: it can hold the new key.
		if err != nil || !isOK(status) || answer.CodeS != "SUCCESS" {
			t.Fatalf("%s %s: HTTP %d %s %v", method, path, status, answer.CodeS, err)
		}
		data, _ := answer.Data.(object)
		return data
	}
	owner := login(c.Username, c.Password)
	id, _ := users(owner, http.MethodPost, "user", object{
		"first_name": name, "last_name": "viewer", "username": name, "password": password,
		"role_system_key": "super_administrator",
	})["unique_id"].(string)
	key, _ := users(login(name, password), http.MethodPost, "user/"+id+"/keys", object{"name": name})["full_api_key"].(string)
	if key == "" {
		t.Fatal("the console minted no API key")
	}
	mask(key)
	readonly := object{"network.management": []string{"readonly"}}
	users(owner, http.MethodPut, "user/"+id+"/role", object{"role_system_key": "administrator", "permissions": readonly})
	// Changing the role leaves no permissions at all.
	users(owner, http.MethodPut, "user/"+id+"/permissions", readonly)
	return key
}
