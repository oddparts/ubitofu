// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package livetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"oddparts.dev/unifi-containers/testkit"
)

// Sandbox is one module directory on one site: ubitofu reads through one proxy
// and the provider through another, so a test can lie to ubitofu alone.
type Sandbox struct {
	t        *testing.T
	Dir      string
	C        *testkit.Controller
	Ubitofu  *Proxy
	Provider *Proxy
	// Secrets are the values of the variables generated code asks for, by a
	// piece of the variable's name.
	Secrets map[string]string

	env   []string
	steps int
}

// Item is one entry of ubitofu's JSON report.
type Item struct {
	Severity string     `json:"severity"`
	Reason   string     `json:"reason_code"`
	Address  string     `json:"address"`
	Type     string     `json:"type"`
	ImportID string     `json:"import_id"`
	Name     string     `json:"name"`
	Paths    [][]string `json:"attribute_paths"`
	Message  string     `json:"message"`
	Next     string     `json:"next"`
}

// Result is one ubitofu run.
type Result struct {
	Code    int
	Stderr  string
	Raw     []byte
	Outcome struct {
		Changed bool   `json:"changed"`
		Items   []Item `json:"items"`
	} `json:"outcome"`
	Error string `json:"error"`
}

func (r Result) reason(reason string) []Item {
	var out []Item
	for _, i := range r.Outcome.Items {
		if i.Reason == reason {
			out = append(out, i)
		}
	}
	return out
}

// blocking says what needs a person, apart from the variables a new secret asks for.
func (r Result) blocking() []string {
	var out []string
	for _, i := range r.Outcome.Items {
		if i.Severity == "blocking" && i.Reason != "secret_variable_needed" {
			out = append(out, fmt.Sprintf("%s %s%s %v: %s", i.Reason, i.Address, i.Type+"/"+i.ImportID, i.Paths, i.Message))
		}
	}
	return out
}

func newSandbox(t *testing.T, c *testkit.Controller) *Sandbox {
	t.Helper()
	target := c.BaseURL
	if c.RootURL != "" {
		target = c.RootURL // the SDK adds /proxy/network itself
	}
	s := &Sandbox{
		t: t, Dir: t.TempDir(), C: c, Secrets: map[string]string{},
		Ubitofu: newProxy(t, target), Provider: newProxy(t, target),
	}
	mask(c.APIKey)
	s.write("providers.tf", requirements()+"\nprovider \"unifi\" {}\n")
	s.env = append(os.Environ(), tofuEnv...)
	s.env = append(s.env, "UNIFI_API="+s.Provider.URL, "UNIFI_INSECURE=true", "UNIFI_SITE="+c.Site)
	s.login(c.Username, c.Password)
	t.Cleanup(s.keep)
	s.tofu("init", "-input=false", "-no-color")
	return s
}

// login points ubitofu and the provider at one account.
func (s *Sandbox) login(username, password string) {
	config := fmt.Sprintf("controller_url = %q\nsite = %q\nverify_tls = false\n", s.Ubitofu.URL, s.C.Site)
	if s.C.APIKey != "" && username == s.C.Username {
		config += "api_key_source = \"env\"\napi_key_ref = \"LIVE_API_KEY\"\n"
		s.setenv("LIVE_API_KEY", s.C.APIKey)
		s.setenv("UNIFI_API_KEY", s.C.APIKey)
	} else {
		config += fmt.Sprintf("dialect = \"classic\"\nusername = %q\npassword_source = \"env\"\npassword_ref = \"LIVE_PASSWORD\"\n", username)
		s.setenv("LIVE_PASSWORD", password)
		s.setenv("UNIFI_API_KEY", "")
		s.setenv("UNIFI_USERNAME", username)
		s.setenv("UNIFI_PASSWORD", password)
	}
	s.write("ubitofu.toml", config)
}

func (s *Sandbox) setenv(name, value string) {
	s.env = append(slices.DeleteFunc(s.env, func(e string) bool { return strings.HasPrefix(e, name+"=") }), name+"="+value)
}

func (s *Sandbox) write(name, content string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.Dir, name), []byte(content), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

// Read returns a file of the module, empty if there is none.
func (s *Sandbox) Read(name string) string {
	s.t.Helper()
	data, err := os.ReadFile(filepath.Join(s.Dir, name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.t.Fatal(err)
	}
	return string(data)
}

// Files is everything ubitofu may write.
func (s *Sandbox) Files() map[string]string {
	s.t.Helper()
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		s.t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		n := e.Name()
		if strings.HasSuffix(n, ".tf") || n == "ubitofu.base.json" || n == "COVERAGE.md" {
			out[n] = s.Read(n)
		}
	}
	return out
}

// code is every .tf file together.
func (s *Sandbox) code() string {
	files := s.Files()
	var names []string
	for n := range files {
		if strings.HasSuffix(n, ".tf") {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	var out strings.Builder
	for _, n := range names {
		out.WriteString(files[n] + "\n")
	}
	return out.String()
}

// Network 11 adds these settings to a new site by itself, some time after start-up:
// openvpn was seen once, on 11.1.65.
var lateSettings = strings.NewReplacer(
	"- field unifi_setting openvpn.x_pregenerated_dh_key: the provider does not map it (looks like a secret)\n", "",
	"- field unifi_setting ssl_inspection.identity_certificate_all_users: the provider does not map it\n", "",
	"- section openvpn: the provider's unifi_setting lacks it\n", "",
)

// Unchanged fails unless the module is byte for byte what before holds, lateSettings aside.
func (s *Sandbox) Unchanged(before map[string]string) {
	s.t.Helper()
	after := s.Files()
	for name := range after {
		if _, ok := before[name]; !ok {
			s.t.Errorf("%s was created:\n%s", name, scrub(after[name]))
		}
	}
	for name, was := range before {
		if lateSettings.Replace(after[name]) != lateSettings.Replace(was) {
			s.t.Errorf("%s changed:\n--- before\n%s\n--- after\n%s", name, scrub(was), scrub(after[name]))
		}
	}
}

// Settle runs the reconcile that forgets captures once they are applied. It must not touch the code.
func (s *Sandbox) Settle() {
	s.t.Helper()
	before := s.code()
	s.Take("reconcile")
	if after := s.code(); after != before {
		s.t.Errorf("reconcile after the apply changed the code:\n--- before\n%s\n--- after\n%s", scrub(before), scrub(after))
	}
}

func (s *Sandbox) command(name string, args ...string) (stdout, stderr []byte, code int) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env = s.Dir, s.env
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		code = exit.ExitCode()
	case err != nil:
		s.t.Fatalf("%s %v: %v", name, args, err)
	}
	return out.Bytes(), errOut.Bytes(), code
}

func (s *Sandbox) tofu(args ...string) []byte {
	s.t.Helper()
	out, errOut, code := s.command("tofu", args...)
	if code != 0 {
		s.artifact("tofu-"+args[0]+".log", string(out)+string(errOut))
		s.t.Fatalf("tofu %s exited %d:\n%s", strings.Join(args, " "), code, scrub(string(errOut)))
	}
	if args[0] == "init" {
		if err := checkProvider(s.Dir); err != nil {
			s.t.Fatal(err)
		}
	}
	return out
}

func (s *Sandbox) Apply() {
	s.t.Helper()
	s.tofu("apply", "-auto-approve", "-input=false", "-no-color")
}

// Run runs ubitofu. Whatever the test is about, the run must send nothing but
// reads, and print no secret.
func (s *Sandbox) Run(args ...string) Result {
	s.t.Helper()
	n, m := len(s.Ubitofu.Requests(0)), len(s.Provider.Requests(0))
	out, errOut, code := s.command(ubitofuBin, append(args, "--format", "json")...)
	r := Result{Code: code, Stderr: string(errOut), Raw: out}
	s.artifact(args[0]+".json", string(out))
	s.artifact(args[0]+".stderr", fmt.Sprintf("exit %d\n%s", code, errOut))
	s.t.Logf("ubitofu %s: exit %d", strings.Join(args, " "), code)

	own, provider := s.Ubitofu.Requests(n), s.Provider.Requests(m)
	s.artifact("requests.log", "ubitofu:\n"+strings.Join(own, "\n")+"\nprovider:\n"+strings.Join(provider, "\n"))
	if w := writes(own); len(w) > 0 {
		s.t.Errorf("ubitofu itself sent more than reads: %v", w)
	}
	if w := writes(provider); len(w) > 0 {
		s.t.Errorf("tofu under ubitofu sent more than reads: %v", w)
	}
	for _, secret := range s.Secrets {
		if bytes.Contains(out, []byte(secret)) || bytes.Contains(errOut, []byte(secret)) {
			s.t.Error("a secret is in ubitofu's output")
		}
	}
	if len(out) > 0 {
		if err := json.Unmarshal(out, &r); err != nil {
			s.t.Fatalf("ubitofu %v: exit %d, not a report: %v\n%s", args, code, err, scrub(string(out)+string(errOut)))
		}
		if len(own) == 0 && r.Error == "" {
			s.t.Error("the proxy saw no request from ubitofu, so it proves nothing")
		}
	}
	return r
}

var variableName = regexp.MustCompile(`(?m)^variable "([^"]+)"`)

// supply sets every variable the generated code declares.
func (s *Sandbox) supply() {
	for _, m := range variableName.FindAllStringSubmatch(s.code(), -1) {
		value := "livetest-unknown-secret"
		for piece, secret := range s.Secrets {
			if strings.Contains(m[1], piece) {
				value = secret
			}
		}
		if value == "livetest-unknown-secret" {
			s.t.Logf("no value is known for var.%s; using a placeholder", m[1])
		}
		s.setenv("TF_VAR_"+m[1], value)
	}
}

// Take runs a command that adds or changes code and must need no person.
func (s *Sandbox) Take(args ...string) Result {
	s.t.Helper()
	r := s.Run(args...)
	s.supply()
	want := 0
	if len(r.reason("secret_variable_needed")) > 0 {
		want = 3
	}
	if r.Code != want || len(r.blocking()) > 0 {
		s.t.Errorf("ubitofu %v: exit %d, want %d; %s %s\n%s", args, r.Code, want, r.Error,
			scrub(r.Stderr), strings.Join(r.blocking(), "\n"))
		if r.Code == 1 {
			s.t.FailNow()
		}
	}
	return r
}

// Change is one resource the next apply would touch.
type Change struct {
	Type      string
	Actions   []string
	Importing bool
	Attrs     []string // top-level attributes with a different known value
	Unknown   []string // and those not known until apply
}

func (c Change) String() string {
	return fmt.Sprintf("%v attributes=%v unknown=%v importing=%t", c.Actions, c.Attrs, c.Unknown, c.Importing)
}

// allowed is the difference a freshly captured module may plan: the import
// reads a secret into state and the code gives its write-only form instead,
// or an imported device records forget_on_destroy in state without touching UniFi.
func (s *Sandbox) allowed(address string, c Change) bool {
	block := s.Block(address)
	return c.Importing && slices.Equal(c.Actions, []string{"update"}) && len(c.Attrs) > 0 &&
		!slices.ContainsFunc(c.Attrs, func(a string) bool {
			if c.Type == "unifi_device" && a == "forget_on_destroy" {
				return false
			}
			return !strings.Contains(block, strings.TrimSuffix(a, "_wo_version")+"_wo")
		})
}

// Plan returns what the next apply would change. Plain imports are not changes.
func (s *Sandbox) Plan() map[string]Change {
	s.t.Helper()
	s.supply()
	s.tofu("plan", "-input=false", "-no-color", "-out=check.tfplan")
	raw := s.tofu("show", "-json", "check.tfplan")
	s.artifact("plan.json", string(raw))
	var plan struct {
		Changes []struct {
			Address string `json:"address"`
			Type    string `json:"type"`
			Mode    string `json:"mode"`
			Change  struct {
				Actions   []string       `json:"actions"`
				Before    map[string]any `json:"before"`
				After     map[string]any `json:"after"`
				Unknown   map[string]any `json:"after_unknown"`
				Importing map[string]any `json:"importing"`
			} `json:"change"`
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal(raw, &plan); err != nil {
		s.t.Fatal(err)
	}
	out := map[string]Change{}
	for _, rc := range plan.Changes {
		a := rc.Change.Actions
		if rc.Mode != "managed" || slices.Equal(a, []string{"no-op"}) {
			continue
		}
		c := Change{Type: rc.Type, Actions: a, Importing: rc.Change.Importing != nil}
		for name, unknown := range rc.Change.Unknown {
			if unknown == true {
				c.Unknown = append(c.Unknown, name)
			}
		}
		for name, before := range rc.Change.Before {
			if !sameKnown(before, rc.Change.After[name], rc.Change.Unknown[name]) {
				c.Attrs = append(c.Attrs, name)
			}
		}
		slices.Sort(c.Attrs)
		slices.Sort(c.Unknown)
		out[rc.Address] = c
	}
	return out
}

// sameKnown compares two planned values, leaving out what is not known until apply.
func sameKnown(before, after, unknown any) bool {
	if unknown == true {
		return true
	}
	if was, ok := before.([]any); ok {
		now, ok2 := after.([]any)
		items, _ := unknown.([]any)
		if !ok2 || len(was) != len(now) {
			return false
		}
		for i := range was {
			var u any
			if i < len(items) {
				u = items[i]
			}
			if !sameKnown(was[i], now[i], u) {
				return false
			}
		}
		return true
	}
	was, ok := before.(map[string]any)
	now, ok2 := after.(map[string]any)
	members, _ := unknown.(map[string]any)
	if !ok || !ok2 || len(members) == 0 {
		return reflect.DeepEqual(before, after)
	}
	for name, value := range was {
		if !sameKnown(value, now[name], members[name]) {
			return false
		}
	}
	return true
}

// Clean fails if the plan holds anything but the allowed differences and those
// of known, which a test has already reported.
func (s *Sandbox) Clean(step string, known map[string]Change) {
	s.t.Helper()
	for address, c := range s.Plan() {
		if _, reported := known[address]; !reported && !s.allowed(address, c) {
			s.t.Errorf("%s: the plan is not empty: %s %s", step, address, c)
		}
	}
}

// Adopt takes the site into the module, applies the imports and returns what the
// plan should not have held.
func (s *Sandbox) Adopt(command string) (Result, map[string]Change) {
	s.t.Helper()
	r := s.Take(command)
	noise := map[string]Change{}
	for address, c := range s.Plan() {
		if !s.allowed(address, c) {
			noise[address] = c
			s.t.Errorf("the plan after %s is not empty: %s %s", command, address, c)
		}
	}
	s.Apply()
	s.Clean("after applying the imports", noise)
	return r, noise
}

var importBlock = regexp.MustCompile(`import \{\s*to\s*=\s*([A-Za-z0-9_.-]+)\s*id\s*=\s*"([^"]*)"\s*\}`)

// Address is where the module imports the object with this id, or "".
func (s *Sandbox) Address(typ, id string) string {
	for _, m := range importBlock.FindAllStringSubmatch(s.code(), -1) {
		if strings.HasPrefix(m[1], typ+".") && strings.EqualFold(m[2], id) {
			return m[1]
		}
	}
	return ""
}

// Block is the resource block at address, or "".
func (s *Sandbox) Block(address string) string {
	typ, name, _ := strings.Cut(address, ".")
	code := s.code()
	start := strings.Index(code, fmt.Sprintf("resource %q %q {", typ, name))
	if start < 0 {
		return ""
	}
	end := strings.Index(code[start:], "\n}")
	return code[start : start+end+2]
}

// SetPassphrase makes the code own a WLAN's passphrase, as a person would, and
// applies it, so that the state holds it too.
func (s *Sandbox) SetPassphrase(address, value string) {
	s.t.Helper()
	block := s.Block(address)
	s.codeEdit(block, withPassphrase(block))
	s.write("livetest-variables.tf", "variable \"livetest_passphrase\" {\n  type      = string\n  sensitive = true\n}\n")
	s.Secrets["livetest"] = value
	s.supply()
	s.Apply()
}

var writeOnlyPassphrase = regexp.MustCompile(`(?m)^ *passphrase_wo(_version)? *=.*\n`)

// withPassphrase swaps the write-only arguments for passphrase: the provider refuses both.
func withPassphrase(block string) string {
	block = writeOnlyPassphrase.ReplaceAllString(block, "")
	return strings.TrimSuffix(block, "\n}") + "\n  passphrase = var.livetest_passphrase\n}"
}

// codeEdit replaces from with to in whichever file holds it.
func (s *Sandbox) codeEdit(from, to string) {
	s.t.Helper()
	for name, content := range s.Files() {
		if strings.HasSuffix(name, ".tf") && strings.Contains(content, from) {
			s.write(name, strings.Replace(content, from, to, 1))
			return
		}
	}
	s.t.Fatalf("no file holds %q", from)
}

// Holds fails unless the block at address matches every pattern.
func (s *Sandbox) Holds(address string, patterns ...string) {
	s.t.Helper()
	block := s.Block(address)
	for _, p := range patterns {
		if !regexp.MustCompile(p).MatchString(block) {
			s.t.Errorf("%s does not match %s:\n%s", address, p, scrub(block))
		}
	}
}
