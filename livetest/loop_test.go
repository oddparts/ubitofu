// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// The automatic capture loop. Each test names the safety rule it protects.

// Loop is the sandbox as a repository that ubitofu-capture runs in, with a bare
// origin and a stand-in for the forge's pull requests.
type Loop struct {
	*Sandbox
	origin, url string

	mu    sync.Mutex
	pulls []*pull
}

type pull struct {
	head, base, body, state string
	merged                  bool
}

func newLoop(s *Sandbox) *Loop {
	s.t.Helper()
	l := &Loop{Sandbox: s, origin: filepath.Join(s.t.TempDir(), "origin.git")}
	forge := httptest.NewServer(http.HandlerFunc(l.serve))
	s.t.Cleanup(forge.Close)
	l.url = forge.URL
	s.write(".gitignore", ".terraform/\n.ubitofu/\n*.tfplan\n*.tfstate*\n")
	l.git(s.Dir, "init", "--quiet", "--bare", "--initial-branch=main", l.origin)
	l.git(s.Dir, "init", "--quiet", "--initial-branch=main")
	l.git(s.Dir, "remote", "add", "origin", l.origin)
	l.publish("start")
	return l
}

func (l *Loop) git(dir string, args ...string) string {
	l.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=person", "-c", "user.email=person@example.test"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		l.t.Fatalf("git %v: %v\n%s", args, err, scrub(string(out)))
	}
	return strings.TrimSpace(string(out))
}

// publish is a person merging what the module holds.
func (l *Loop) publish(message string) {
	l.t.Helper()
	l.git(l.Dir, "add", "-A")
	l.git(l.Dir, "commit", "--quiet", "--allow-empty", "-m", message)
	l.git(l.Dir, "push", "--quiet", "--force", "origin", "main")
}

// sync brings the module to origin's main, keeping the state.
func (l *Loop) sync() {
	l.t.Helper()
	l.git(l.Dir, "fetch", "--quiet", "origin", "main")
	l.git(l.Dir, "reset", "--quiet", "--hard", "FETCH_HEAD")
	l.git(l.Dir, "clean", "--quiet", "-fd")
}

func (l *Loop) serve(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var in map[string]string
	_ = json.NewDecoder(r.Body).Decode(&in)
	view := func(n int, p *pull) object {
		return object{
			"number": n, "html_url": fmt.Sprintf("%s/pulls/%d", l.url, n),
			"head": object{"ref": p.head, "repo": object{"full_name": "test/module"}}, "base": object{"ref": p.base},
		}
	}
	var n int
	_, _ = fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/api/v1/repos/test/module"), "/pulls/%d", &n)
	switch {
	case r.Method == http.MethodGet:
		open := []object{}
		for i, p := range l.pulls {
			if p.state == "open" && r.URL.Query().Get("page") == "1" {
				open = append(open, view(i+1, p))
			}
		}
		_ = json.NewEncoder(w).Encode(open)
	case strings.HasSuffix(r.URL.Path, "/merge"):
		p := l.pulls[n-1]
		cmd := exec.Command("git", "update-ref", "refs/heads/"+p.base, in["head_commit_id"])
		cmd.Dir = l.origin
		if err := cmd.Run(); err != nil {
			w.WriteHeader(http.StatusConflict)
			return
		}
		p.state, p.merged = "closed", true
	case r.Method == http.MethodPost:
		l.pulls = append(l.pulls, &pull{head: in["head"], base: in["base"], body: in["body"], state: "open"})
		_ = json.NewEncoder(w).Encode(view(len(l.pulls), l.pulls[len(l.pulls)-1]))
	default:
		p := l.pulls[n-1]
		if in["state"] != "" {
			p.state = in["state"]
		}
		if in["body"] != "" {
			p.body = in["body"]
		}
		_ = json.NewEncoder(w).Encode(view(n, p))
	}
}

// capture runs one mode of the recipe and returns its exit code. Like Run, it
// fails the test if anything was written to UniFi.
func (l *Loop) capture(args ...string) int {
	l.t.Helper()
	l.supply()
	saved := l.env
	defer func() { l.env = saved }()
	l.setenv("GITHUB_EVENT_NAME", "schedule")
	l.setenv("GITHUB_REPOSITORY", "test/module")
	l.setenv("GITHUB_API_URL", l.url+"/api/v1")
	l.setenv("UBITOFU_TOKEN", "livetest-token")
	n, m := len(l.Ubitofu.Requests(0)), len(l.Provider.Requests(0))
	// The controller booted minutes ago, which would otherwise hold every capture.
	out, errOut, code := l.command(captureBin, append(args, "--ubitofu", ubitofuBin, "--min-uptime", "0")...)
	l.artifact("capture-"+args[0]+".log", fmt.Sprintf("exit %d\n%s\n%s", code, out, errOut))
	l.t.Logf("ubitofu-capture %s: exit %d\n%s", strings.Join(args, " "), code, scrub(string(errOut)))
	if w := append(writes(l.Ubitofu.Requests(n)), writes(l.Provider.Requests(m))...); len(w) > 0 {
		l.t.Errorf("ubitofu-capture %v sent more than reads: %v", args, w)
	}
	return code
}

// propose runs a capture with automatic merging and returns the last pull
// request, empty if there is none.
func (l *Loop) propose() pull {
	l.t.Helper()
	l.sync()
	if code := l.capture("capture", "--automerge"); code != 0 {
		l.t.Fatalf("capture: exit %d", code)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.pulls) == 0 {
		return pull{}
	}
	return *l.pulls[len(l.pulls)-1]
}

// accept merges the first capture, which records the versions.
func (l *Loop) accept() {
	l.t.Helper()
	if p := l.propose(); !p.merged {
		l.t.Fatalf("the first capture did not merge: %+v\n%s", p, p.body)
	}
	l.sync()
}

func (l *Loop) held() bool {
	return l.git(l.origin, "for-each-ref", "refs/heads/ubitofu/apply-failed") != ""
}

// tryApply applies and reports whether tofu succeeded.
func (s *Sandbox) tryApply() bool {
	s.t.Helper()
	out, errOut, code := s.command("tofu", "apply", "-auto-approve", "-input=false", "-no-color")
	s.artifact("apply.log", string(out)+string(errOut))
	s.t.Logf("tofu apply: exit %d", code)
	return code == 0
}

// gate merges what the module holds and runs the check before an apply of it. It
// is true if the apply may go ahead. Unlike capture it supplies no secrets.
func (l *Loop) gate() bool {
	l.t.Helper()
	l.publish("deploy")
	out, errOut, code := l.command(captureBin, "gate", "--ubitofu", ubitofuBin)
	l.artifact("gate.log", fmt.Sprintf("exit %d\n%s\n%s", code, out, errOut))
	return code == 0
}

func (g groups) name(t *testing.T, i int) string {
	t.Helper()
	name, _ := g.ui.get(t, firewallGroups.collection, g.ids[i])["name"].(string)
	return name
}

// Rule 3, remember what was captured: a UI edit after a capture is merged, and
// before the base file catches up, is still UniFi's alone. Without the base entry
// a return to the old value reads as a code change, which apply would revert.
func TestUIEditBetweenMergeAndBaseUpdate(t *testing.T) {
	g := newGroups(t, 2)
	// Merged and not applied: the state still holds the old name.
	g.rename(t, 0, "ui-name")
	g.s.Take("reconcile")
	g.rename(t, 0, "group-1")
	g.s.Take("reconcile")
	g.s.Holds(g.at[0], says("name", "group-1"))
	g.s.Clean("after the return before any apply", g.noise)

	// Applied, with the entry still in the base file.
	g.rename(t, 0, "ui-name")
	g.s.Take("reconcile")
	g.s.Apply()
	if !strings.Contains(g.s.Read("ubitofu.base.json"), g.at[0]) {
		t.Fatal("the base entry is already gone, so this proves nothing")
	}
	g.rename(t, 0, "group-1")
	g.s.Take("reconcile")
	g.s.Holds(g.at[0], says("name", "group-1"))
	g.s.Clean("after the return behind the base file", g.noise)

	// And a merged code change there is not taken for a conflict.
	g.s.Apply()
	g.s.codeEdit(`"group-1"`, `"code-name"`)
	g.s.Settle()
}

// Rule 4, check that an apply stuck: the controller drops part of a write. The
// read back must notice, and later captures must wait for a person.
func TestApplyTheControllerPartlyIgnores(t *testing.T) {
	g := newGroups(t, 2)
	l := newLoop(g.s)
	g.s.codeEdit(`"group-1"`, `"code-name"`)
	g.s.codeEdit(`"10.0.1.1"`, `"10.0.1.50"`)
	l.publish("rename and renumber")
	g.s.Provider.Alter("/rest/firewallgroup/"+g.ids[0], func(body []byte) ([]byte, int) {
		var o object
		if err := json.Unmarshal(body, &o); err != nil {
			t.Errorf("the write is not JSON: %v", err)
		}
		o["name"] = "group-1"
		out, err := json.Marshal(o)
		if err != nil {
			t.Error(err)
		}
		return out, 0
	})
	// The provider may or may not notice; either way the recipe must.
	outcome := "failure"
	if g.s.tryApply() {
		outcome = "success"
	}
	g.s.Provider.Alter("/rest/firewallgroup/"+g.ids[0], nil)
	if got := g.name(t, 0); got != "group-1" {
		t.Fatalf("UniFi holds %q, so nothing was ignored", got)
	}
	code := l.capture("applied", "--outcome", outcome)
	if !l.held() || (outcome == "success") != (code != 0) {
		t.Errorf("apply %s, recipe exit %d, captures held %t", outcome, code, l.held())
	}
	if p := l.propose(); p.merged {
		t.Errorf("a capture merged by itself after an ignored write:\n%s", p.body)
	}
}

// Rule 4: an apply that fails halfway holds every capture for a person until one
// succeeds, and reconcile reverts neither the applied nor the waiting change.
func TestApplyThatFailsHalfway(t *testing.T) {
	g := newGroups(t, 2)
	l := newLoop(g.s)
	g.rename(t, 0, "first-ui")
	l.accept()
	g.s.Apply()
	g.s.codeEdit(`"first-ui"`, `"first-code"`)
	g.s.codeEdit(`"group-2"`, `"second-code"`)
	l.publish("rename both")
	g.s.Provider.Alter("/rest/firewallgroup/"+g.ids[1], func([]byte) ([]byte, int) { return nil, http.StatusBadRequest })
	if g.s.tryApply() {
		t.Fatal("the apply succeeded, so nothing failed halfway")
	}
	g.s.Provider.Alter("/rest/firewallgroup/"+g.ids[1], nil)
	if a, b := g.name(t, 0), g.name(t, 1); a != "first-code" || b != "group-2" {
		t.Fatalf("UniFi holds %q and %q, want only the first applied", a, b)
	}
	if code := l.capture("applied", "--outcome", "failure"); code != 0 || !l.held() {
		t.Fatalf("exit %d, captures held %t", code, l.held())
	}
	g.rename(t, 0, "after-failure")
	if p := l.propose(); p.merged || p.head != "ubitofu/review" {
		t.Errorf("a capture after a failed apply merged by itself: %+v", p)
	}
	l.git(l.Dir, "fetch", "--quiet", "origin", "ubitofu/review")
	l.git(l.Dir, "reset", "--quiet", "--hard", "FETCH_HEAD")
	g.s.Holds(g.at[0], says("name", "after-failure"))
	g.s.Holds(g.at[1], says("name", "second-code"))
	l.publish("merge the review")
	g.s.Apply()
	if code := l.capture("applied", "--outcome", "success"); code != 0 || l.held() {
		t.Errorf("after a good apply: exit %d, captures held %t", code, l.held())
	}
	if got := g.name(t, 1); got != "second-code" {
		t.Errorf("UniFi holds %q", got)
	}
}

// Rule 1, never apply over an uncaptured UI change: a conflict stops the apply
// until a person settles it, and the unrelated capture is not lost.
func TestConflictThenApply(t *testing.T) {
	g := newGroups(t, 2)
	l := newLoop(g.s)
	g.s.codeEdit(`"group-1"`, `"code-name"`)
	g.rename(t, 0, "ui-name")
	g.rename(t, 1, "other-edit")
	if r := g.s.Run("reconcile"); r.Code != 3 || !has(r.reason("concurrent_value_conflict"), g.at[0]) {
		t.Fatalf("exit %d, want 3 with a conflict: %s", r.Code, r.Raw)
	}
	if l.gate() {
		t.Error("the apply was let through over the conflict")
	}
	g.s.codeEdit(`"code-name"`, `"ui-name"`)
	if !l.gate() {
		t.Fatal("still refused after the conflict was settled")
	}
	if !l.held() {
		t.Error("the gate did not record that an apply starts")
	}
	g.s.Apply()
	if code := l.capture("applied", "--outcome", "success"); code != 0 || l.held() {
		t.Errorf("after a good apply: exit %d, captures held %t", code, l.held())
	}
	g.s.Settle()
	if a, b := g.name(t, 0), g.name(t, 1); a != "ui-name" || b != "other-edit" {
		t.Errorf("after the apply UniFi holds %q and %q", a, b)
	}
	g.s.Clean("after the settled conflict", g.noise)
}

// Rule 1: a new object whose secret nobody has supplied stops the apply, and
// supplying it must not change the secret in UniFi.
func TestMissingSecretThenApply(t *testing.T) {
	radiusServer := func(port int, secret string) []object {
		return []object{{"ip": "192.0.2.10", "port": port, "x_secret": secret}}
	}
	// One case per type whose secret the provider will not do without.
	for _, c := range []struct {
		typ, collection string
		body            func(s site, secret string) object
		stored          func(object) any
	}{
		{"unifi_radius_user", "rest/account", func(_ site, secret string) object {
			return object{"name": "alpha-user", "x_password": secret}
		}, func(o object) any { return o["x_password"] }},
		{"unifi_hotspot_op", "rest/hotspotop", func(_ site, secret string) object {
			return object{"name": "alpha-operator", "x_password": secret}
		}, func(o object) any { return o["x_password"] }},
		{"unifi_radius_profile", "rest/radiusprofile", func(_ site, secret string) object {
			return object{
				"name": "alpha-profile", "accounting_enabled": true,
				"auth_servers": radiusServer(1812, secret), "acct_servers": radiusServer(1813, secret),
			}
		}, func(o object) any {
			return []any{field(o["auth_servers"], "x_secret"), field(o["acct_servers"], "x_secret")}
		}},
		{"unifi_vpn_server", "rest/networkconf", func(s site, secret string) object {
			// UniFi refuses an L2TP server while the site's own RADIUS server is off.
			s.ui.call(s.t, http.MethodPut, "set/setting/radius", object{"key": "radius", "enabled": true})
			return object{
				"name": "alpha-l2tp", "purpose": "remote-user-vpn", "vpn_type": "l2tp-server", "enabled": true,
				"ip_subnet": "10.99.230.1/24", "l2tp_interface": "wan", "l2tp_local_wan_ip": "any",
				"radiusprofile_id": s.first("rest/radiusprofile", nil), "x_ipsec_pre_shared_key": secret,
			}
		}, func(o object) any { return o["x_ipsec_pre_shared_key"] }},
		{"unifi_vpn_client", "rest/networkconf", func(_ site, secret string) object {
			return object{
				"name": "alpha-wireguard", "purpose": "vpn-client", "vpn_type": "wireguard-client", "enabled": true,
				"ip_subnet": "10.99.231.2/24", "wireguard_interface": "wan", "x_wireguard_private_key": secret,
				"wireguard_client_mode": "manual", "wireguard_client_peer_ip": "192.0.2.20",
				"wireguard_client_peer_port": 51820, "wireguard_client_peer_public_key": wireguardKey("peer"),
				"dhcpd_dns_1": "192.0.2.53",
			}
		}, func(o object) any { return o["x_wireguard_private_key"] }},
		{"unifi_wlan", wlans.collection, func(s site, secret string) object {
			o := wlans.create(s, "alpha-ppsk", 1)
			o["private_preshared_keys_enabled"] = true
			o["private_preshared_keys"] = []object{{"password": secret, "networkconf_id": s.lan()}}
			return o
		}, func(o object) any { return field(o["private_preshared_keys"], "password") }},
	} {
		t.Run(c.typ, func(t *testing.T) {
			g := newGroups(t, 2)
			l := newLoop(g.s)
			secret, rotated := passphrase("alpha-"+kebab(kind{typ: c.typ})), passphrase("rotated-"+kebab(kind{typ: c.typ}))
			if c.typ == "unifi_vpn_client" {
				secret, rotated = wireguardKey(secret), wireguardKey(rotated)
			}
			body := c.body(site{t, g.ui}, secret)
			id := idOf(g.ui.create(t, c.collection, body))
			got := g.ui.get(t, c.collection, id)
			before := c.stored(got)
			var sent object
			if data, err := json.Marshal(body); err != nil || json.Unmarshal(data, &sent) != nil {
				t.Fatal("the new object is not JSON")
			}
			if !reflect.DeepEqual(before, c.stored(sent)) {
				t.Fatal("UniFi does not return the secret it was given, so a changed one would go unseen")
			}
			switch c.typ {
			case "unifi_vpn_client":
				g.s.Secrets["private_key"] = secret
				g.s.Secrets["public_key"] = wireguardKey("peer")
			case "unifi_wlan":
				// UniFi replaces x_passphrase on a PPSK WLAN, so read what it stored.
				if psk, _ := got["x_passphrase"].(string); psk != "" {
					mask(psk)
					g.s.Secrets["ppsk_psk"] = psk
				}
				g.s.Secrets["password"] = secret
			default:
				g.s.Secrets["alpha"] = secret
			}
			r := g.s.Run("reconcile")
			at := g.s.Address(c.typ, id)
			if r.Code != 3 || at == "" || !has(r.reason("secret_variable_needed"), at) {
				t.Fatalf("exit %d, want 3 asking for the secret of %q: %s", r.Code, at, scrub(string(r.Raw)))
			}
			if l.gate() {
				t.Error("the apply was let through without the secret")
			}
			n := len(g.s.Provider.Requests(0))
			if g.s.tryApply() {
				t.Error("tofu applied without the secret")
			}
			if w := writes(g.s.Provider.Requests(n)); len(w) > 0 {
				t.Errorf("the failed apply wrote: %v", w)
			}
			g.s.supply()
			g.ui.edit(t, c.collection, id, c.body(site{t, g.ui}, rotated))
			if r := g.s.Run("reconcile", "--dry-run"); !has(r.reason("live_secret_change_uncapturable"), at) || l.gate() {
				t.Errorf("want the apply refused for the secret UniFi has now: %s", scrub(string(r.Raw)))
			}
			g.ui.edit(t, c.collection, id, body)
			if c.typ == "unifi_wlan" {
				if psk, _ := g.ui.get(t, c.collection, id)["x_passphrase"].(string); psk != "" {
					mask(psk)
					g.s.Secrets["ppsk_psk"] = psk
					g.s.supply()
				}
			}
			if !l.gate() {
				t.Fatal("still refused with the secret supplied")
			}
			g.s.Apply()
			g.s.Settle()
			if !reflect.DeepEqual(c.stored(g.ui.get(t, c.collection, id)), before) {
				t.Error("the apply changed the secret in UniFi")
			}
			g.s.Clean("after supplying the secret", g.noise)
		})
	}
}

// wireguardKey is a key in WireGuard's form, the same for the same name.
func wireguardKey(name string) string {
	sum := sha256.Sum256([]byte(name))
	key := base64.StdEncoding.EncodeToString(sum[:])
	mask(key)
	return key
}

// field is one member of the first object in a list.
func field(list any, name string) any {
	if l, _ := list.([]any); len(l) > 0 {
		if o, ok := l[0].(object); ok {
			return o[name]
		}
	}
	return nil
}

// Rule 1: a change ubitofu cannot write stops the apply until a person makes the
// code match.
func TestUnsupportedChangeThenApply(t *testing.T) {
	g := newGroups(t, 2)
	l := newLoop(g.s)
	const expression = `join("-", ["group", "1"])`
	g.s.codeEdit(`"group-1"`, expression)
	g.rename(t, 0, "ui-name")
	r := g.s.Run("reconcile")
	if r.Code != 3 || !has(r.reason("edit_refused"), g.at[0]) || !strings.Contains(g.s.Block(g.at[0]), expression) {
		t.Fatalf("exit %d, want 3 with the edit refused and the code kept: %s", r.Code, r.Raw)
	}
	if l.gate() {
		t.Error("the apply was let through, and would undo UniFi's change")
	}
	g.s.codeEdit(expression, `"ui-name"`)
	if !l.gate() {
		t.Fatal("still refused after the code was made to match")
	}
	g.s.Apply()
	if got := g.name(t, 0); got != "ui-name" {
		t.Errorf("UniFi holds %q", got)
	}
	g.s.Clean("after the hand edit", g.noise)
}

// Rule 5, distrust the first capture after an upgrade: one that blanks a setting
// looks like a UI edit, so only a person may merge it.
func TestUpgradeThatBlanksSettings(t *testing.T) {
	g := newGroups(t, 2)
	l := newLoop(g.s)
	g.rename(t, 0, "before-accept")
	l.accept()
	g.rename(t, 0, "ordinary-edit")
	if p := l.propose(); !p.merged {
		t.Fatalf("an ordinary capture did not merge, so a held one proves nothing:\n%s", p.body)
	}
	l.sync()
	main := l.git(l.origin, "rev-parse", "main")

	version := regexp.MustCompile(`"version"\s*:\s*"[^"]*"`)
	g.s.Ubitofu.Rewrite("/stat/sysinfo", func(body []byte) []byte {
		return version.ReplaceAll(body, []byte(`"version":"99.0.0"`))
	})
	blank := regexp.MustCompile(`"group_members"\s*:\s*\[[^\]]*\]`)
	empty := func(body []byte) []byte { return blank.ReplaceAll(body, []byte(`"group_members":[]`)) }
	for _, suffix := range []string{"", "/" + g.ids[0], "/" + g.ids[1]} {
		g.s.Ubitofu.Rewrite("/rest/firewallgroup"+suffix, empty)
		g.s.Provider.Rewrite("/rest/firewallgroup"+suffix, empty)
	}
	p := l.propose()
	if p.merged || p.head != "ubitofu/review" || !strings.Contains(p.body, "99.0.0") {
		t.Errorf("want the capture held for the upgrade: %+v", p)
	}
	if got := l.git(l.origin, "rev-parse", "main"); got != main {
		t.Error("main moved")
	}
}

// Rule 2, a capture records and never acts: a setting that plans a diff on every
// run is left alone. Nothing tells its new value from one the capture made, so a
// person merges.
func TestSettingThatAlwaysPlansADiff(t *testing.T) {
	g := newGroups(t, 2)
	l := newLoop(g.s)
	g.rename(t, 1, "first-edit")
	l.accept()
	g.s.Apply()
	const expression = `"g-${formatdate("YYYYMMDDhhmmss", plantimestamp())}"`
	g.s.codeEdit(`"group-1"`, expression)
	g.s.Apply()
	time.Sleep(time.Second) // the date in the name has moved on
	if _, ok := g.s.Plan()[g.at[0]]; !ok {
		t.Fatal("the plan is empty, so this proves nothing")
	}
	l.publish("name by date")
	ui, _ := g.ui.get(t, firewallGroups.collection, g.ids[0])["name"].(string)
	g.ui.edit(t, firewallGroups.collection, g.ids[0], object{"group_members": []string{"10.0.1.1", "10.0.1.99"}})
	p := l.propose()
	if p.merged || p.head != "ubitofu/review" || !strings.Contains(p.body, "another value") {
		t.Errorf("want the capture held for the date: %+v", p)
	}
	l.git(g.s.Dir, "fetch", "--quiet", "origin", p.head)
	l.git(g.s.Dir, "reset", "--quiet", "--hard", "FETCH_HEAD")
	g.s.Holds(g.at[0], regexp.QuoteMeta(expression), `10\.0\.1\.99`)
	if got := g.name(t, 0); got != ui {
		t.Errorf("a capture changed UniFi's name from %q to %q", ui, got)
	}
	if !l.gate() {
		t.Error("the diff alone refuses every apply")
	}
}
