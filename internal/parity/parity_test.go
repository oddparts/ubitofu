// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package parity runs the Python and Go reconcile on the same recordings and
// compares .tf files, exit codes and report items. testdata/ledger.json lists
// the differences that are meant.
//
// The recordings are hand-made models of plans, not captured from a provider,
// except the "fixture" cases: the Python tests' plans from OpenTofu 1.12.
package parity

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"oddparts.dev/ubitofu/internal/config"
	"oddparts.dev/ubitofu/internal/run"
)

// recording is testdata/cases/NAME.json.
type recording struct {
	Fixture string            // a plan and records under tests/fixtures/reconcile/refresh
	Site    string            // "default" when empty
	Quiet   bool              // neither tool has anything to report
	Files   map[string]string // the module, without the setting the harness adds
	Objects []object          // what the plan says of each managed object
	Reads   map[string]read   // what an import reads, by import id
	Records map[string][]any  // controller collections, by path below the site
	// NoSetting leaves unifi_setting out of the module and the plan.
	NoSetting bool
}

// object is one managed object: state, then what UniFi and the code changed.
type object struct {
	Address  string
	State    values
	UI, Code values
	Gone     bool // deleted in UniFi
}

type read struct {
	Type   string
	Values values
}

type values = map[string]any

type outcome struct {
	exit  int
	files map[string]string // every .tf file
	items []string          // "reason address path", sorted
}

func TestParity(t *testing.T) {
	python := findPython(t)
	cases, err := filepath.Glob("testdata/cases/*.json")
	if err != nil || len(cases) == 0 {
		t.Fatalf("no cases: %v", err)
	}
	var ledger map[string]map[string]string // case, difference, reason
	load(t, "testdata/ledger.json", &ledger)
	for _, path := range cases {
		name := strings.TrimSuffix(filepath.Base(path), ".json")
		listed := ledger[name]
		delete(ledger, name)
		t.Run(name, func(t *testing.T) {
			var rec recording
			load(t, path, &rec)
			rec.Site = cmp.Or(rec.Site, "default")
			py := python.run(t, rec)
			got := runGo(t, rec)
			// Two tools that both do nothing agree about nothing.
			if quiet := len(py.items)+len(got.items) == 0; quiet != rec.Quiet {
				t.Errorf("quiet is %t, but the recording says %t", quiet, rec.Quiet)
			}
			found := differences(py, got)
			for _, d := range found {
				if listed[d] == "" {
					t.Errorf("difference not in the ledger: %q", d)
				}
			}
			for _, d := range slices.Sorted(maps.Keys(listed)) {
				if !slices.Contains(found, d) {
					t.Errorf("in the ledger but no longer happens: %q", d)
				}
			}
			if t.Failed() {
				t.Logf("python: exit %d\n%s\n%v", py.exit, strings.Join(py.items, "\n"), py.files)
				t.Logf("go: exit %d\n%s\n%v", got.exit, strings.Join(got.items, "\n"), got.files)
			}
		})
	}
	for name := range ledger {
		t.Errorf("the ledger names a case that does not exist: %s", name)
	}
}

type pythonCLI struct{ interpreter, source string }

// findPython takes UBITOFU_PYTHON, or python3, and skips the test if the package
// does not import there, unless UBITOFU_PARITY_REQUIRED=1.
func findPython(t *testing.T) pythonCLI {
	t.Helper()
	source, err := filepath.Abs("../../src")
	if err != nil {
		t.Fatal(err)
	}
	p := pythonCLI{os.Getenv("UBITOFU_PYTHON"), source}
	if p.interpreter == "" {
		p.interpreter = "python3"
	}
	if out, err := p.command("-c", "import ubitofu.cli").CombinedOutput(); err != nil {
		if os.Getenv("UBITOFU_PARITY_REQUIRED") == "1" {
			t.Fatalf("the Python ubitofu does not run: %v\n%s", err, out)
		}
		t.Skipf("the Python ubitofu does not run: %v", err)
	}
	// Opened so that go test does not reuse a result after the Python changes.
	err = filepath.WalkDir(source, func(path string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, ".py") {
			_, err = os.ReadFile(path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (p pythonCLI) command(args ...string) *exec.Cmd {
	cmd := exec.Command(p.interpreter, args...)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+p.source, "PYTHONDONTWRITEBYTECODE=1")
	return cmd
}

// sandbox is one tool's copy of a recording.
type sandbox struct {
	module, config, tofu, log string
	unrecorded                []string // requests the server had no answer for
}

func newSandbox(t *testing.T, rec recording) *sandbox {
	t.Helper()
	root := t.TempDir()
	s := &sandbox{
		module: filepath.Join(root, "module"), config: filepath.Join(root, "ubitofu.toml"),
		tofu: filepath.Join(root, "bin", "tofu"), log: filepath.Join(root, "unrecorded"),
	}
	for _, dir := range []string{s.module, filepath.Dir(s.tofu)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := maps.Clone(rec.Files)
	if !rec.NoSetting {
		files["setting.tf"] = "resource \"unifi_setting\" \"this\" {}\n"
	}
	for name, text := range files {
		put(t, filepath.Join(s.module, name), []byte(text))
	}
	plan, schema, collections := replay(t, rec)
	put(t, filepath.Join(root, "plan.json"), plan)
	put(t, filepath.Join(root, "schema.json"), schema)
	reads, err := json.Marshal(rec.Reads)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(root, "reads.json"), reads)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, s.tofu); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/proxy/network/")
		path = strings.TrimPrefix(path, "api/s/"+rec.Site+"/")
		records, ok := collections[strings.Replace(path, "/site/"+rec.Site+"/", "/site/{site}/", 1)]
		if !ok || r.Method != http.MethodGet {
			s.unrecorded = append(s.unrecorded, r.Method+" "+r.URL.Path)
			http.Error(w, "no recording", http.StatusNotImplemented)
			return
		}
		var body any
		switch {
		case !strings.HasPrefix(path, "v2/"):
			body = values{"meta": values{"rc": "ok"}, "data": records}
		case strings.HasSuffix(path, "global/config/network") && len(records) == 1:
			body = records[0] // the one endpoint that is an object
		default:
			body = records
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(server.Close)
	put(t, s.config, fmt.Appendf(nil,
		"controller_url = %q\nsite = %q\napi_key_source = \"env\"\napi_key_ref = \"PARITY_KEY\"\nworkdir = %q\n",
		server.URL, rec.Site, s.module))
	t.Setenv("PARITY_KEY", "synthetic")
	// A race build of the fake would sleep a second at every exit.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	return s
}

// finish reads what the tool left, and fails on any request without a recording.
func (s *sandbox) finish(t *testing.T, tool string, exit int, report []byte) outcome {
	t.Helper()
	asked, err := os.ReadFile(s.log)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if len(asked) > 0 || len(s.unrecorded) > 0 {
		t.Fatalf("%s asked for what was not recorded: %s%v", tool, asked, s.unrecorded)
	}
	out := outcome{exit: exit, files: map[string]string{}}
	names, err := filepath.Glob(filepath.Join(s.module, "*.tf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		out.files[filepath.Base(name)] = string(data)
	}
	var doc struct {
		Outcome struct {
			Items []struct {
				Reason  string  `json:"reason_code"`
				Address *string `json:"address"`
				Paths   [][]any `json:"attribute_paths"`
			}
		}
	}
	if err := json.Unmarshal(report, &doc); err != nil {
		t.Fatalf("%s report: %v\n%s", tool, err, report)
	}
	for _, i := range doc.Outcome.Items {
		// Python's two whole-run summaries. The exit code says the same.
		if i.Address == nil && (i.Reason == "no_change" || i.Reason == "reconciliation_blocked") {
			continue
		}
		address := "-"
		if i.Address != nil {
			address = *i.Address
		}
		// Python lists an object's paths in one item, Go one item per path.
		if len(i.Paths) == 0 {
			out.items = append(out.items, i.Reason+" "+address)
		}
		for _, path := range i.Paths {
			var segments []string
			for _, segment := range path {
				segments = append(segments, fmt.Sprint(segment))
			}
			out.items = append(out.items, i.Reason+" "+address+" "+strings.Join(segments, "."))
		}
	}
	slices.Sort(out.items)
	return out
}

func (p pythonCLI) run(t *testing.T, rec recording) outcome {
	t.Helper()
	s := newSandbox(t, rec)
	report := filepath.Join(filepath.Dir(s.config), "report.json")
	cmd := p.command("-m", "ubitofu", "reconcile", "--config", s.config, "--format", "json", "--output", report)
	cmd.Env = append(cmd.Env, "PATH="+filepath.Dir(s.tofu)+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	code := 0
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(report)
	if err != nil || code != 0 && code != 3 {
		unrecorded, _ := os.ReadFile(s.log)
		t.Fatalf("python exit %d: %s%s%v", code, out, unrecorded, s.unrecorded)
	}
	return s.finish(t, "python", code, data)
}

// doer stands in for the controller client the Go binary does not have yet.
// Once cmd/ubitofu's connect returns a client, call that here instead.
type doer struct{ base string }

var errNotFound = errors.New("not found")

func (d doer) Do(ctx context.Context, method, path string, _, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, d.base+"/proxy/network/"+path, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return errNotFound
	default:
		return errors.New(res.Status)
	}
	data, err := io.ReadAll(res.Body)
	raw, ok := out.(*json.RawMessage)
	if !ok {
		return fmt.Errorf("unexpected %T", out)
	}
	*raw = data
	return err
}

func runGo(t *testing.T, rec recording) outcome {
	t.Helper()
	s := newSandbox(t, rec)
	cfg, err := config.Load(s.config, os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	rep := run.Reconcile(t.Context(), run.Options{
		Config: cfg, Controller: doer{cfg.ControllerURL}, TofuBinary: s.tofu,
		NotFound: func(err error) bool { return errors.Is(err, errNotFound) },
		Warn:     func(err error) { t.Log("go warns:", err) },
	})
	if rep.Err != nil {
		t.Fatalf("go: %v (%v)", rep.Err, s.unrecorded)
	}
	data, err := rep.JSON()
	if err != nil {
		t.Fatal(err)
	}
	return s.finish(t, "go", rep.Exit(false), data)
}

// differences words each way the two outcomes differ; the ledger holds these.
func differences(py, got outcome) []string {
	var out []string
	if py.exit != got.exit {
		out = append(out, fmt.Sprintf("exit: python %d, go %d", py.exit, got.exit))
	}
	names := maps.Clone(py.files)
	maps.Copy(names, got.files)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		a, inPython := py.files[name]
		b, inGo := got.files[name]
		switch {
		case !inGo:
			out = append(out, fmt.Sprintf("file %s: only python has it: %q", name, a))
		case !inPython:
			out = append(out, fmt.Sprintf("file %s: only go has it: %q", name, b))
		case a != b:
			x, y, line := trim(a, b)
			out = append(out, fmt.Sprintf("file %s: from line %d python has %q, go has %q", name, line, x, y))
		}
	}
	counts := map[string]int{}
	for _, item := range py.items {
		counts[item]++
	}
	for _, item := range got.items {
		counts[item]--
	}
	for _, item := range slices.Sorted(maps.Keys(counts)) {
		if n := counts[item]; n > 0 {
			out = append(out, "item only from python: "+item)
		} else if n < 0 {
			out = append(out, "item only from go: "+item)
		}
	}
	return out
}

// trim drops the whole lines a and b share at both ends.
func trim(a, b string) (x, y string, line int) {
	p, q := strings.SplitAfter(a, "\n"), strings.SplitAfter(b, "\n")
	for line = 1; len(p) > 0 && len(q) > 0 && p[0] == q[0]; line++ {
		p, q = p[1:], q[1:]
	}
	for len(p) > 0 && len(q) > 0 && p[len(p)-1] == q[len(q)-1] {
		p, q = p[:len(p)-1], q[:len(q)-1]
	}
	return strings.Join(p, ""), strings.Join(q, ""), line
}

func load(t *testing.T, path string, out any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func put(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
