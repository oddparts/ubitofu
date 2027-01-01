// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"oddparts.dev/ubitofu/internal/config"
)

// lab is a module in a git checkout, with a bare origin, a fake forge and fake
// tofu and ubitofu that do what files in ctl say.
type lab struct {
	t                 *testing.T
	origin, work, ctl string
	forge             *httptest.Server
	pulls             []*fakePull
	requests          []string
	mergeStatus       int
	merging           func()              // called before a merge is answered
	statuses          map[string][]string // by commit, oldest first: "name=state"
	forgejo           bool
	info              controllerInfo
	out               bytes.Buffer
}

type fakePull struct {
	Number                         int
	Head, Base, Title, Body, State string
	Merged                         bool
	How                            string
}

const fakeTofu = `#!/bin/sh
case "$1" in
init) ;;
plan) [ -f "$CTL/plan-fails-at-once" ] || { [ -f "$CTL/plan-fails" ] && [ -f "$CTL/captured" ]; } &&
	{ echo "Error: ${TF_VAR_wlan_psk:-a value} was refused by https://admin:hunter2@unifi.example.test" >&2; exit 1; }
	for a; do case "$a" in -out=*) if [ -f "$CTL/captured" ]; then cp "$CTL/after.json" "${a#-out=}"; else cp "$CTL/before.json" "${a#-out=}"; fi;; esac; done ;;
show) cat "$3" ;;
esac
`

const fakeUbitofu = `#!/bin/sh
[ "$1" = --version ] && { echo "ubitofu $(cat "$CTL/version")"; exit 0; }
echo "$*" >>"$CTL/args"
case "$*" in *--dry-run*) exit "$(cat "$CTL/dry" 2>/dev/null || echo 0)";; esac
while [ $# -gt 0 ]; do [ "$1" = --output ] && out=$2; shift; done
(cd "$CTL/../work/net" && . "$CTL/edit.sh")
cp "$CTL/report.json" "$out"
: >"$CTL/captured"
exit "$(cat "$CTL/exit" 2>/dev/null || echo 0)"
`

func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=person", "GIT_AUTHOR_EMAIL=person@example.test",
		"GIT_COMMITTER_NAME=person", "GIT_COMMITTER_EMAIL=person@example.test")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

const emptyPlan = `{"format_version":"1.2"}`

func newLab(t *testing.T) *lab {
	t.Helper()
	root := t.TempDir()
	l := &lab{
		t: t, origin: filepath.Join(root, "origin.git"), work: filepath.Join(root, "work"),
		ctl: filepath.Join(root, "ctl"), info: controllerInfo{version: "10.0.1", uptime: 48 * time.Hour},
	}
	bin := filepath.Join(root, "bin")
	for _, dir := range []string{l.ctl, bin, filepath.Join(l.work, "net")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(bin, "tofu"), fakeTofu)
	write(t, filepath.Join(bin, "ubitofu"), fakeUbitofu)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("CTL", l.ctl)
	t.Setenv("NOTIFY_CTL", l.ctl)
	t.Setenv("UNIFI_API_KEY", "key")
	sh(t, root, "init", "--quiet", "--bare", "--initial-branch=main", l.origin)
	sh(t, l.work, "init", "--quiet", "--initial-branch=main")
	write(t, filepath.Join(l.work, "net", "ubitofu.toml"),
		"controller_url = \"https://unifi.example.test\"\nsite = \"default\"\napi_key_source = \"env\"\n"+
			"api_key_ref = \"UNIFI_API_KEY\"\nworkdir = \""+filepath.Join(l.work, "net")+"\"\n")
	write(t, filepath.Join(l.work, "net", "main.tf"), "name = \"one\"\n")
	write(t, filepath.Join(l.work, "net", ".terraform.lock.hcl"), "provider \"example.test/unifi\" {\n  version = \"1.0.0\"\n}\n")
	sh(t, l.work, "add", "-A")
	sh(t, l.work, "commit", "--quiet", "-m", "start")
	sh(t, l.work, "remote", "add", "origin", l.origin)
	sh(t, l.work, "push", "--quiet", "origin", "main")
	l.forge = httptest.NewServer(http.HandlerFunc(l.serve))
	t.Cleanup(l.forge.Close)
	l.set("version", "v1")
	l.set("before.json", emptyPlan)
	l.set("after.json", emptyPlan)
	l.captures("two")
	return l
}

func (l *lab) set(name, content string) { write(l.t, filepath.Join(l.ctl, name), content) }

// captures makes the next reconcile write name into main.tf, with these report items.
func (l *lab) captures(name string, more ...string) {
	l.set("edit.sh", fmt.Sprintf("echo 'name = \"%s\"' >main.tf\n", name))
	items := append([]string{`{"severity":"info","reason_code":"live_only_change","address":"unifi_x.a",` +
		`"attribute_paths":[["name"]],"old":"one","new":"` + name + `","message":"Changed in UniFi."}`}, more...)
	l.report([]string{"main.tf"}, items...)
}

func (l *lab) report(changed []string, items ...string) {
	paths, _ := json.Marshal(changed)
	l.set("report.json", fmt.Sprintf(`{"outcome":{"summary":"the summary","items":[%s],"payload":{"changed_paths":%s}}}`,
		strings.Join(items, ","), paths))
}

func (l *lab) serve(w http.ResponseWriter, r *http.Request) {
	l.requests = append(l.requests, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
	var in map[string]string
	_ = json.NewDecoder(r.Body).Decode(&in)
	view := func(p *fakePull) map[string]any {
		return map[string]any{
			"number": p.Number, "html_url": fmt.Sprintf("https://forge.example.test/pulls/%d", p.Number),
			"head": map[string]any{"ref": p.Head, "repo": map[string]any{"full_name": "me/net"}},
			"base": map[string]any{"ref": p.Base},
		}
	}
	var n int
	rest := r.URL.Path[strings.Index(r.URL.Path, "/repos/me/net")+len("/repos/me/net"):]
	_, _ = fmt.Sscanf(rest, "/pulls/%d", &n)
	switch {
	case strings.HasSuffix(rest, "/statuses"):
		list := []any{}
		for i, s := range l.statuses[strings.Split(rest, "/")[2]] {
			name, state, _ := strings.Cut(s, "=")
			key := map[bool]string{false: "state", true: "status"}[l.forgejo]
			// One to a page, newest first.
			if n := len(l.statuses[strings.Split(rest, "/")[2]]) - i; r.URL.Query().Get("page") == fmt.Sprint(n) {
				list = append(list, map[string]any{"id": i + 1, "context": name, key: state})
			}
		}
		_ = json.NewEncoder(w).Encode(list)
	case r.Method == http.MethodGet:
		open := []any{}
		for _, p := range l.pulls {
			if p.State == "open" && r.URL.Query().Get("page") == "1" {
				open = append(open, view(p))
			}
		}
		_ = json.NewEncoder(w).Encode(open)
	case strings.HasSuffix(rest, "/merge"):
		if l.merging != nil {
			l.merging()
		}
		if l.mergeStatus != 0 {
			w.WriteHeader(l.mergeStatus)
			return
		}
		p := l.pulls[n-1]
		sha := in["sha"] + in["head_commit_id"]
		sh(l.t, l.origin, "update-ref", "refs/heads/"+p.Base, sha)
		p.State, p.Merged, p.How = "closed", true, in["merge_method"]+in["Do"]
	case r.Method == http.MethodPost:
		p := &fakePull{Number: len(l.pulls) + 1, Head: in["head"], Base: in["base"], Title: in["title"], Body: in["body"], State: "open"}
		l.pulls = append(l.pulls, p)
		_ = json.NewEncoder(w).Encode(view(p))
	case r.Method == http.MethodPatch:
		p := l.pulls[n-1]
		if in["state"] != "" {
			p.State = in["state"]
		}
		if in["body"] != "" {
			p.Title, p.Body = in["title"], in["body"]
		}
		_ = json.NewEncoder(w).Encode(view(p))
	}
}

// run runs one mode from a fresh checkout of origin's main, as CI does.
func (l *lab) run(args ...string) error {
	l.t.Helper()
	sh(l.t, l.work, "fetch", "--quiet", "origin", "main")
	sh(l.t, l.work, "reset", "--quiet", "--hard", "FETCH_HEAD")
	sh(l.t, l.work, "clean", "--quiet", "-fd")
	_ = os.Remove(filepath.Join(l.ctl, "captured"))
	api := l.forge.URL + "/api/v3"
	if l.forgejo {
		api = l.forge.URL + "/api/v1"
	}
	env := map[string]string{
		"GITHUB_EVENT_NAME": "schedule", "GITHUB_REPOSITORY": "me/net", "GITHUB_API_URL": api, "UBITOFU_TOKEN": "tok",
	}
	l.out.Reset()
	args = slices.Insert(args, 1, "--config", filepath.Join(l.work, "net", "ubitofu.toml"),
		"--notify", `printf '%s|%s\n' "$UBITOFU_TITLE" "$UBITOFU_MESSAGE" >>"$NOTIFY_CTL/notified"`)
	return run(l.t.Context(), args, func(k string) string { return env[k] }, options{
		stdout:  &l.out,
		connect: func(context.Context, config.Config) (controllerInfo, error) { return l.info, nil },
	})
}

func (l *lab) capture(args ...string) {
	l.t.Helper()
	if err := l.run(append([]string{"capture"}, args...)...); err != nil {
		l.t.Fatalf("capture: %v\n%s", err, l.out.String())
	}
}

// show is a file on a branch of origin, or "" if there is none.
func (l *lab) show(branch, file string) string {
	cmd := exec.Command("git", "show", branch+":"+file)
	cmd.Dir = l.origin
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(out)
}

// marked says whether origin records an apply that is not confirmed.
func (l *lab) marked() bool {
	return sh(l.t, l.origin, "for-each-ref", "refs/heads/ubitofu/apply-failed") != ""
}

func (l *lab) notices() int {
	data, _ := os.ReadFile(filepath.Join(l.ctl, "notified"))
	return strings.Count(string(data), "UniFi")
}

func (l *lab) last() *fakePull {
	l.t.Helper()
	if len(l.pulls) == 0 {
		l.t.Fatalf("no pull request:\n%s", l.out.String())
	}
	return l.pulls[len(l.pulls)-1]
}

// accepted is a lab with one capture merged, so its versions are recorded.
func accepted(t *testing.T) *lab {
	t.Helper()
	l := newLab(t)
	l.capture()
	p := l.last()
	sh(t, l.origin, "update-ref", "refs/heads/main", "refs/heads/"+p.Head)
	sh(t, l.origin, "update-ref", "-d", "refs/heads/"+p.Head)
	p.State = "closed"
	l.captures("three")
	return l
}

func TestTheFirstCaptureRecordsTheVersionsAndMerges(t *testing.T) {
	l := newLab(t)
	l.capture("--automerge")
	if p := l.last(); !p.Merged || l.notices() != 0 {
		t.Errorf("want it merged and nobody told: %+v, %d notices", p, l.notices())
	}
	if l.show("main", "net/main.tf") != "name = \"two\"\n" || !strings.Contains(l.show("main", "net/ubitofu.versions.json"), "10.0.1") {
		t.Error("the capture or the versions are not on main")
	}
	l.info.version = "11.0.0"
	l.captures("three")
	l.capture("--automerge")
	if p := l.last(); p.Merged || p.Head != "ubitofu/review" || !strings.Contains(p.Body, "controller 10.0.1 is now 11.0.0") {
		t.Errorf("want the upgrade shown to a person: %+v", p)
	}
	tip, told := sh(t, l.origin, "rev-parse", "ubitofu/review"), l.notices()
	l.capture("--automerge")
	if got := sh(t, l.origin, "rev-parse", "ubitofu/review"); got != tip || len(l.pulls) != 2 || l.notices() != told {
		t.Errorf("an unchanged proposal was pushed or told again: %s %s, %d pulls, %d notices", tip, got, len(l.pulls), l.notices())
	}
}

func TestSafeCaptureMergesOnBothForges(t *testing.T) {
	for _, forgejo := range []bool{false, true} {
		l := accepted(t)
		l.forgejo = forgejo
		l.capture("--automerge")
		p := l.last()
		if p.Head != "ubitofu/auto" || !p.Merged || l.show("main", "net/main.tf") != "name = \"three\"\n" {
			t.Fatalf("forgejo=%t: not merged: %+v\n%s", forgejo, p, l.out.String())
		}
		if l.show("ubitofu/auto", "net/main.tf") != "" || l.notices() != 1 {
			t.Errorf("forgejo=%t: the branch stayed or a person was told: %d notices", forgejo, l.notices())
		}
		want, method := "Bearer tok", "PUT"
		if forgejo {
			want, method = "token tok", "POST"
		}
		last := l.requests[len(l.requests)-1]
		if !strings.HasPrefix(last, method+" ") || !strings.HasSuffix(last, want) {
			t.Errorf("merge request %q, want %s with %q", last, method, want)
		}
	}
}

func TestAutomergeIsOptIn(t *testing.T) {
	l := accepted(t)
	l.capture()
	if p := l.last(); p.Head != "ubitofu/auto" || p.Merged || l.notices() != 2 {
		t.Errorf("want an open pull request and a notice: %+v, %d notices", p, l.notices())
	}
}

func TestExitThreeStillProposesWhatWasWritten(t *testing.T) {
	l := accepted(t)
	l.captures("three", `{"severity":"blocking","reason_code":"concurrent_value_conflict","address":"unifi_x.b",`+
		`"attribute_paths":[["name"]],"old":"mine","new":"theirs","message":"Both changed."}`,
		`{"severity":"blocking","reason_code":"listing_failed","address":null,"type":"unifi_y","message":"Not listed."}`)
	l.set("exit", "3")
	l.capture("--automerge")
	p := l.last()
	if !p.Merged || !strings.Contains(p.Body, "NEEDS YOU") || !strings.Contains(p.Body, "unifi_x.b name") ||
		!strings.Contains(p.Body, "unifi_y ()\n    Not listed.") {
		t.Errorf("want the capture merged and the conflict shown: %+v", p)
	}
	data, _ := os.ReadFile(filepath.Join(l.ctl, "notified"))
	if !strings.Contains(string(data), "concurrent_value_conflict unifi_x.b") || strings.Contains(string(data), "theirs") {
		t.Errorf("the notice should name the object and no value:\n%s", data)
	}
}

func TestWhatNeedsAPerson(t *testing.T) {
	planning := func(address, actions string) string {
		return `{"format_version":"1.2","resource_changes":[{"address":"` + address +
			`","change":{"actions":["` + actions + `"],"before":{"name":"a"},"after":{"name":"b"}}}]}`
	}
	for name, c := range map[string]struct {
		break_ func(*lab)
		reason string
	}{
		"upgraded controller": {func(l *lab) { l.info.version = "11.0.0" }, "controller 10.0.1 is now 11.0.0"},
		"upgraded ubitofu":    {func(l *lab) { l.set("version", "v2") }, "ubitofu v1 is now v2"},
		"restarted":           {func(l *lab) { l.info.uptime = time.Minute }, "restarted"},
		"no uptime":           {func(l *lab) { l.info.uptime = 0 }, "does not say how long"},
		"new secret": {func(l *lab) {
			l.captures("three", `{"severity":"blocking","reason_code":"secret_variable_needed","address":"unifi_x.c"}`)
			l.set("exit", "3")
		}, "needs a secret"},
		"a new action": {func(l *lab) { l.set("after.json", planning("unifi_x.z", "update")) }, "would now update it"},
		"still planned": {func(l *lab) {
			l.set("before.json", planning("unifi_x.a", "update"))
			l.set("after.json", planning("unifi_x.a", "update"))
		}, "captured setting name"},
		"another value": {func(l *lab) {
			l.set("before.json", planning("unifi_x.z", "update"))
			l.set("after.json", strings.Replace(planning("unifi_x.z", "update"), `"name":"b"`, `"name":"hunter2"`, 1))
		}, "unifi_x.z: the plan would now give name another value"},
		"a value no longer known": {func(l *lab) {
			l.set("before.json", planning("unifi_x.z", "update"))
			l.set("after.json", strings.Replace(planning("unifi_x.z", "update"), `"after":{"name":"b"}`, `"after":{},"after_unknown":{"name":true}`, 1))
		}, "unifi_x.z: the plan would now give name another value"},
		"plan fails":      {func(l *lab) { l.set("plan-fails", "") }, "tofu plan fails"},
		"an unknown file": {func(l *lab) { l.set("edit.sh", "echo x=1 >main.tf; echo x=1 >stray.tf") }, "net/stray.tf"},
	} {
		t.Run(name, func(t *testing.T) {
			l := accepted(t)
			c.break_(l)
			l.capture("--automerge")
			p := l.last()
			if p.Head != "ubitofu/review" || p.Merged || !strings.Contains(p.Body, c.reason) {
				t.Errorf("want review for %q: %s merged=%t\n%s", c.reason, p.Head, p.Merged, p.Body)
			}
			if l.show("ubitofu/review", "net/stray.tf") != "" {
				t.Error("a file ubitofu did not report was committed")
			}
			if strings.Contains(p.Body+l.out.String(), "hunter2") {
				t.Error("a planned value was shown")
			}
		})
	}
}

// Either plan can fail with a provider's error that quotes a value.
func TestAFailedPlanShowsNoSecret(t *testing.T) {
	t.Setenv("TF_VAR_wlan_psk", "hunter2-psk")
	for _, when := range []string{"plan-fails", "plan-fails-at-once"} {
		l := accepted(t)
		l.set(when, "")
		err := l.run("capture", "--automerge")
		text := fmt.Sprint(err, l.out.String())
		if !strings.Contains(text, "[redacted] was refused") || strings.Contains(text, "hunter2") {
			t.Errorf("%s: %s", when, text)
		}
	}
}

// A setting with a time in it proposes something else in each plan, so a person
// decides: nothing tells it from a value that the capture changed.
func TestATimeInAPlannedValue(t *testing.T) {
	planning := func(after, unknown string) string {
		return `{"format_version":"1.2","resource_changes":[{"address":"unifi_x.z","change":{"actions":["update"],` +
			`"before":{"name":"net-1"},"after":` + after + `,"after_unknown":` + unknown + `}}]}`
	}
	const unknown = `{"name":true}`
	for name, c := range map[string]struct {
		code, before, after string
		merged              bool
	}{
		"plantimestamp":    {"plantimestamp()", planning(`{"name":"20260731"}`, "{}"), planning(`{"name":"20260801"}`, "{}"), false},
		"timestamp":        {"timestamp()", planning("{}", unknown), planning("{}", unknown), false},
		"another's new id": {"unifi_x.a.id", planning("{}", unknown), planning("{}", unknown), true},
	} {
		l := accepted(t)
		l.set("edit.sh", "echo '# captured' >>main.tf\necho 'resource \"unifi_x\" \"z\" {\n  name = "+c.code+"\n}' >>main.tf")
		l.set("before.json", c.before)
		l.set("after.json", c.after)
		l.capture("--automerge")
		if p := l.last(); p.Merged != c.merged {
			t.Errorf("%s: merged %t\n%s", name, p.Merged, p.Body)
		}
	}
}

func TestAnApplyThatFailedHoldsCapturesUntilOneSucceeds(t *testing.T) {
	l := accepted(t)
	// Success that did not stick: the read back still differs.
	l.set("dry", "4")
	if err := l.run("applied", "--outcome", "success"); err == nil {
		t.Error("a write that did not stick passed")
	}
	l.capture("--automerge")
	if p := l.last(); p.Merged || !strings.Contains(p.Body, "did not stick") {
		t.Errorf("merged after a failed write: %+v", p)
	}
	if err := l.run("applied", "--outcome", "failure"); err != nil {
		t.Fatal(err)
	}
	l.set("dry", "0")
	if err := l.run("applied", "--outcome", "success"); err != nil {
		t.Fatal(err)
	}
	l.capture("--automerge")
	if p := l.last(); !p.Merged {
		t.Errorf("still held after a good apply: %+v\n%s", p, p.Body)
	}
}

func TestGate(t *testing.T) {
	l := newLab(t)
	for code, want := range map[string]string{"0": "", "3": "needs a person", "4": "not captured", "1": "did not finish"} {
		l.set("dry", code)
		err := l.run("gate")
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("exit %s: %v, want %q", code, err, want)
		}
	}
}

func TestAPersonsCommitsAreNeverOverwritten(t *testing.T) {
	l := newLab(t)
	l.capture()
	person := filepath.Join(t.TempDir(), "person")
	sh(t, l.work, "clone", "--quiet", "--branch", "ubitofu/auto", l.origin, person)
	write(t, filepath.Join(person, "net", "main.tf"), "name = \"fixed by hand\"\n")
	sh(t, person, "commit", "--quiet", "-am", "resolve")
	sh(t, person, "push", "--quiet")
	tip := sh(t, l.origin, "rev-parse", "ubitofu/auto")
	l.captures("three")
	l.capture()
	if got := sh(t, l.origin, "rev-parse", "ubitofu/auto"); got != tip {
		t.Errorf("the person's commit was replaced")
	}
	if l.notices() != 2 {
		t.Errorf("%d notices, want the person told that the capture waits", l.notices())
	}
	// A run with nothing to propose leaves it too.
	l.set("edit.sh", "")
	l.report(nil)
	l.capture()
	if got := sh(t, l.origin, "rev-parse", "ubitofu/auto"); got != tip || l.last().State != "open" {
		t.Errorf("the person's branch was dropped")
	}
}

func TestAProposalUniFiNoLongerBacksIsClosed(t *testing.T) {
	l := newLab(t)
	l.capture()
	l.set("edit.sh", "")
	l.report(nil)
	l.capture("--allow-delete", "unifi_x.a, unifi_x.b")
	if l.last().State != "closed" || l.show("ubitofu/auto", "net/main.tf") != "" {
		t.Errorf("the stale proposal is still there: %+v", l.last())
	}
	args, _ := os.ReadFile(filepath.Join(l.ctl, "args"))
	if !strings.Contains(string(args), "--allow-delete unifi_x.a --allow-delete unifi_x.b") {
		t.Errorf("the release was not passed on: %s", args)
	}
}

func TestGateRefusesOldCode(t *testing.T) {
	l := newLab(t)
	old := sh(t, l.work, "rev-parse", "HEAD")
	write(t, filepath.Join(l.work, "net", "main.tf"), "name = \"captured\"\n")
	sh(t, l.work, "commit", "--quiet", "-am", "capture")
	sh(t, l.work, "push", "--quiet", "origin", "main")
	sh(t, l.work, "reset", "--quiet", "--hard", old)
	o := options{stdout: &l.out, prefix: "ubitofu", base: "main", ubitofu: "ubitofu", config: filepath.Join(l.work, "net", "ubitofu.toml")}
	if err := gate(t.Context(), o); err == nil || !strings.Contains(err.Error(), "main is now at") {
		t.Errorf("code without a merged capture passed: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(l.ctl, "args")); len(got) != 0 {
		t.Errorf("UniFi was read for a stale commit: %s", got)
	}
}

// If the job dies during the apply, nothing else says that it was cut short.
func TestAPassingGateHoldsCapturesUntilTheApplyIsConfirmed(t *testing.T) {
	l := accepted(t)
	l.set("dry", "4")
	if err := l.run("gate"); err == nil || l.marked() {
		t.Errorf("a refused gate marked an apply: %v", err)
	}
	l.set("dry", "0")
	saved := filepath.Join(l.ctl, "saved")
	if err := l.run("gate", "--plan", saved); err != nil || !l.marked() {
		t.Fatalf("no apply was marked: %v", err)
	}
	if args, _ := os.ReadFile(filepath.Join(l.ctl, "args")); !strings.Contains(string(args), "--dry-run --detailed-exitcode --plan "+saved) {
		t.Errorf("the saved plan was not checked: %s", args)
	}
	l.capture("--automerge")
	if p := l.last(); p.Merged || !strings.Contains(p.Body, "has not been confirmed") {
		t.Errorf("merged during an apply: %+v", p)
	}
	if err := l.run("applied", "--outcome", "success"); err != nil || l.marked() {
		t.Fatalf("still marked after a good apply: %v", err)
	}
	l.capture("--automerge")
	if p := l.last(); !p.Merged {
		t.Errorf("still held after a good apply: %+v\n%s", p, p.Body)
	}
}

func TestGateRefusesWhenItCannotMarkTheApply(t *testing.T) {
	l := newLab(t)
	write(t, filepath.Join(l.origin, "hooks", "pre-receive"), "#!/bin/sh\nexit 1\n")
	if err := l.run("gate"); err == nil || !strings.Contains(err.Error(), "cannot record") {
		t.Errorf("passed: %v", err)
	}
}

func TestAReleasedDeletionStaysReleasedWhileProposed(t *testing.T) {
	l := newLab(t)
	l.set("edit.sh", "echo >main.tf")
	l.report([]string{"main.tf"}, `{"severity":"info","reason_code":"controller_resource_deleted","address":"unifi_x.a"}`)
	l.capture("--allow-delete", "unifi_x.a")
	if p := l.last(); !strings.Contains(p.Title, "delete unifi_x.a") {
		t.Errorf("the deletion is not in the title: %q", p.Title)
	}
	_ = os.Remove(filepath.Join(l.ctl, "args"))
	l.capture()
	if args, _ := os.ReadFile(filepath.Join(l.ctl, "args")); !strings.Contains(string(args), "--allow-delete unifi_x.a --released-delete unifi_x.a") {
		t.Errorf("the next run did not keep the release: %s", args)
	}
	// Changed code was not there to be released.
	sh(t, l.work, "reset", "--quiet", "--hard", "origin/main")
	write(t, filepath.Join(l.work, "net", "main.tf"), "name = \"mine\"\n")
	sh(t, l.work, "commit", "--quiet", "-am", "change the code")
	sh(t, l.work, "push", "--quiet", "origin", "HEAD:main")
	_ = os.Remove(filepath.Join(l.ctl, "args"))
	l.capture()
	if args, _ := os.ReadFile(filepath.Join(l.ctl, "args")); strings.Contains(string(args), "--allow-delete") ||
		!strings.Contains(string(args), "--released-delete unifi_x.a") {
		t.Errorf("released past a change to the code: %s", args)
	}
	// Closing the proposal withdraws it.
	l.last().State = "closed"
	_ = os.Remove(filepath.Join(l.ctl, "args"))
	l.capture()
	if args, _ := os.ReadFile(filepath.Join(l.ctl, "args")); strings.Contains(string(args), "-delete") {
		t.Errorf("released after the proposal was closed: %s", args)
	}
}

func TestAHeldDeletionStaysHeldWhileProposed(t *testing.T) {
	l := newLab(t)
	l.captures("two")
	l.set("edit.sh", `echo '{"version":1,"entries":[],"held_deletions":["unifi_x.b"]}' >ubitofu.base.json`)
	l.report([]string{"ubitofu.base.json"})
	l.capture()
	l.capture()
	if args, _ := os.ReadFile(filepath.Join(l.ctl, "args")); !strings.Contains(string(args), "--hold-delete unifi_x.b") {
		t.Errorf("the next run was not told: %s", args)
	}
}

func TestAFailedMergeIsReported(t *testing.T) {
	l := accepted(t)
	l.mergeStatus = http.StatusMethodNotAllowed
	before := l.notices()
	l.capture("--automerge")
	if l.last().Merged || l.notices() != before {
		t.Errorf("told a person while the checks may still run: %s", l.out.String())
	}
	l.capture("--automerge")
	data, _ := os.ReadFile(filepath.Join(l.ctl, "notified"))
	if l.last().Merged || !strings.Contains(string(data), "the merge failed") {
		t.Errorf("the failed merge passed silently:\n%s", data)
	}
}

func TestACaptureMergesOnceItsChecksPass(t *testing.T) {
	l := accepted(t)
	l.mergeStatus = http.StatusMethodNotAllowed
	l.capture("--automerge")
	l.mergeStatus = 0
	before := l.notices()
	l.capture("--automerge", "--merge-method", "rebase")
	if p := l.last(); !p.Merged || p.Number != 2 || p.How != "rebase" || l.notices() != before {
		t.Errorf("want the same pull request merged by rebase: %+v\n%s", p, l.out.String())
	}
}

func TestTheBaseMayMoveBetweenMergeAttempts(t *testing.T) {
	l := accepted(t)
	l.mergeStatus = http.StatusMethodNotAllowed
	before := l.notices()
	tries := 0
	l.merging = func() {
		if tries++; tries > 1 {
			l.mergeStatus = 0 // the forge would take it now
			return
		}
		tree := sh(t, l.origin, "rev-parse", "main^{tree}")
		sh(t, l.origin, "update-ref", "refs/heads/main", sh(t, l.origin, "commit-tree", tree, "-p", "main", "-m", "other"))
	}
	l.capture("--automerge")
	if p := l.last(); p.Merged || tries != 1 || l.notices() != before {
		t.Errorf("merged onto a base it was not checked with, or told a person: %d tries %+v", tries, p)
	}
	l.merging, l.mergeStatus = nil, 0
	l.capture("--automerge")
	if p := l.last(); !p.Merged {
		t.Errorf("the next run did not merge it: %+v\n%s", p, l.out.String())
	}
}

func TestARequiredStatusDecidesTheMerge(t *testing.T) {
	const flag = "deployment/plan"
	for name, c := range map[string]struct {
		statuses []string
		merged   bool
		told     int
	}{
		"missing":                {nil, false, 0},
		"another name":           {[]string{"lint=success"}, false, 0},
		"pending":                {[]string{flag + "=pending"}, false, 0},
		"failed":                 {[]string{flag + "=pending", flag + "=failure"}, false, 1},
		"cannot tell":            {[]string{flag + "=error"}, false, 1},
		"successful":             {[]string{flag + "=pending", "lint=failure", flag + "=success"}, true, 0},
		"pending again":          {[]string{flag + "=success", flag + "=pending"}, false, 0},
		"passed after a failure": {[]string{flag + "=failure", flag + "=success"}, true, 0},
	} {
		for _, forgejo := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s forgejo=%t", name, forgejo), func(t *testing.T) {
				l := accepted(t)
				l.forgejo = forgejo
				before := l.notices()
				l.capture("--automerge", "--require-status", flag)
				if l.last().Merged || l.notices() != before {
					t.Fatalf("a new commit has no status yet: %+v", l.last())
				}
				l.statuses = map[string][]string{sh(t, l.origin, "rev-parse", "ubitofu/auto"): c.statuses}
				for range 2 {
					if !l.last().Merged {
						l.capture("--automerge", "--require-status", flag)
					}
				}
				if got := l.notices() - before; l.last().Merged != c.merged || got != c.told || len(l.pulls) != 2 {
					t.Errorf("merged=%t told %d times, want %t and %d\n%s", l.last().Merged, got, c.merged, c.told, l.out.String())
				}
			})
		}
	}
}

func TestAStatusOfAnOlderHeadDoesNotCount(t *testing.T) {
	l := accepted(t)
	l.capture("--automerge", "--require-status", "plan")
	l.statuses = map[string][]string{sh(t, l.origin, "rev-parse", "ubitofu/auto"): {"plan=success"}}
	l.captures("four")
	l.capture("--automerge", "--require-status", "plan")
	if p := l.last(); p.Merged {
		t.Errorf("the new commit has no status: %+v", p)
	}
}

func TestPullRequestEventsAreRefused(t *testing.T) {
	for _, event := range []string{"pull_request", "pull_request_target", "pull_request_review"} {
		t.Setenv("LEAKED", "")
		env := map[string]string{"GITHUB_EVENT_NAME": event, "UBITOFU_ENV": "LEAKED=yes"}
		err := run(t.Context(), []string{"capture"}, func(k string) string { return env[k] }, options{stdout: io.Discard})
		if err == nil || !strings.Contains(err.Error(), "refusing") || os.Getenv("LEAKED") != "" {
			t.Errorf("%s: %v", event, err)
		}
	}
}

func TestEnvironment(t *testing.T) {
	t.Setenv("A_KEY", "")
	var out bytes.Buffer
	if err := setEnvironment("# comment\n\nA_KEY=v=1\n", &out); err != nil || os.Getenv("A_KEY") != "v=1" || out.String() != "::add-mask::v=1\n" {
		t.Errorf("%v %q %q", err, os.Getenv("A_KEY"), out.String())
	}
	t.Setenv("TF_VAR_unifi_key", "")
	if err := setEnvironment("TF_VAR_unifi_key=v", io.Discard); err != nil || os.Getenv("TF_VAR_unifi_key") != "v" {
		t.Errorf("a lower-case variable was refused: %v", err)
	}
	if err := setEnvironment("hunter2", io.Discard); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("want an error that repeats nothing: %v", err)
	}
}

// Only a forge's runner takes the mask command; elsewhere it prints the secret.
func TestSecretsAreMaskedOnlyUnderActions(t *testing.T) {
	for _, actions := range []bool{false, true} {
		t.Setenv("A_KEY", "")
		var out bytes.Buffer
		env := map[string]string{"UBITOFU_ENV": "A_KEY=hunter2"}
		if actions {
			env["GITHUB_ACTIONS"] = "true"
		}
		_ = run(t.Context(), []string{"gate", "--config", "none.toml"}, func(k string) string { return env[k] }, options{stdout: &out})
		if strings.Contains(out.String(), "hunter2") != actions {
			t.Errorf("actions=%t: %q", actions, out.String())
		}
	}
}

// The controller's credential may come from the job itself, not from UBITOFU_ENV.
func TestTheHookGetsNoCredentialsButItsOwn(t *testing.T) {
	l := accepted(t)
	for name, value := range map[string]string{
		"UNIFI_API_KEY": "canary", "TF_VAR_psk": "canary", "AWS_SECRET_ACCESS_KEY": "canary", "RUN_URL": "canary",
		"NOTIFY_TOKEN": "its-own", "https_proxy": "http://proxy.example.test", "LC_ALL": "C.UTF-8",
	} {
		t.Setenv(name, value)
	}
	if err := l.run("applied", "--outcome", "failure", "--notify", `env >"$NOTIFY_CTL/hook"`); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(l.ctl, "hook"))
	got := string(data)
	for _, want := range []string{"PATH=", "NOTIFY_TOKEN=its-own", "https_proxy=http", "LC_ALL=C.UTF-8", "UBITOFU_TITLE=UniFi"} {
		if !strings.Contains(got, want) {
			t.Errorf("the hook lacks %s", want)
		}
	}
	if strings.Contains(got, "canary") {
		t.Errorf("the hook got a variable that is not its own:\n%s", got)
	}
}

func TestBodyKeepsUniFisTextInert(t *testing.T) {
	var r report
	r.Outcome.Items = []item{{Severity: "info", Reason: "live_only_change", Address: "unifi_x.a", New: json.RawMessage("\"``` @everyone\"")}}
	body := r.body(nil)
	if !strings.Contains(body, "````text\n") || strings.Index(body, "@everyone") < strings.Index(body, "````text") {
		t.Errorf("a name can leave the code block:\n%s", body)
	}
}

func TestForgeStatusesPrefersFirstNonEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "1" {
			_, _ = io.WriteString(w, "[]")
			return
		}
		_, _ = io.WriteString(w, `[
			{"id": 1, "context": "ci/both", "state": "success", "status": "success"},
			{"id": 2, "context": "ci/forgejo", "status": "pending"},
			{"id": 3, "context": "ci/github", "state": "failure"}
		]`)
	}))
	defer srv.Close()
	f := forge{api: srv.URL, repo: "me/net", token: "tok"}
	got, err := f.statuses(t.Context(), "deadbeef")
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"ci/both": "success", "ci/forgejo": "pending", "ci/github": "failure"} {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
}
