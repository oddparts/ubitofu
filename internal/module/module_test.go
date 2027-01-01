// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package module

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func write(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func load(t *testing.T, files map[string]string) *Module {
	t.Helper()
	m, err := Load(write(t, files))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func uses(m *Module, address string) []string {
	var out []string
	for _, r := range m.References(address) {
		out = append(out, strings.TrimSpace(fmt.Sprintf("%s:%d %s", r.File, r.Line, r.From)))
	}
	return out
}

func imports(m *Module) []string {
	var out []string
	for _, i := range m.Imports {
		out = append(out, i.File.Name+" "+i.To)
	}
	return out
}

func fileNames(m *Module) []string {
	var out []string
	for _, f := range m.Files {
		out = append(out, f.Name)
	}
	return out
}

func equal(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestReferences(t *testing.T) {
	m := load(t, map[string]string{
		"a.tf": `resource "z" "gone" { x = z.gone.id }
resource "z" "gone_too" { x = 1 }
import {
  to = z.gone
  id = "1"
}
moved {
  from = z.old
  to   = z.gone
}
removed {
  from = z.gone
}
output "o" { value = z.gone_too.id }
`,
		"b.tf": `resource "p" "one" {
  s = { zone = [z.gone.id] }
  t = "pre-${z.gone.id}"
  u = z["gone"].id
  h = <<EOT
${z.gone.name}
EOT
  f = [for k in [1] : z.gone.id]
  # z.gone.id in a comment
  l = "z.gone.id"
  lifecycle {
    ignore_changes       = [x]
    replace_triggered_by = [z.gone]
    precondition {
      condition     = z.gone.id != ""
      error_message = "x"
    }
  }
  dynamic "port" {
    for_each = z.gone.ports
    content { n = z.gone.id }
  }
  depends_on = [z.gone]
}
locals { all = z.gone }
`,
	})
	equal(t, uses(m, "z.gone"), []string{
		"b.tf:2 p.one", "b.tf:3 p.one", "b.tf:4 p.one", "b.tf:6 p.one", "b.tf:8 p.one",
		"b.tf:13 p.one", "b.tf:15 p.one", "b.tf:20 p.one", "b.tf:21 p.one", "b.tf:23 p.one",
		"b.tf:25",
	})
	equal(t, uses(m, "z.gone_too"), []string{"a.tf:14"})
	equal(t, uses(m, "z.old"), nil)
	equal(t, imports(m), []string{"a.tf z.gone"})
}

func TestReferenceForms(t *testing.T) {
	m := load(t, map[string]string{"a.tf": `locals {
  long  = resource.z.gone.id
  splat = z.gone[*].id
  key   = z.gone["k"].id
  twice = [z.gone.id, z.gone.id]
  other = [data.z.gone.id, var.gone, z.gone_not.id, list[0]]
}
`})
	equal(t, uses(m, "z.gone"), []string{"a.tf:2", "a.tf:3", "a.tf:4", "a.tf:5"})
}

func TestImports(t *testing.T) {
	m := load(t, map[string]string{"a.tf": `import {
  to = z.many["a \"b\""]
  id = "1"
}
import {
  to = z.counted[0]
  id = "2"
}
import {
  for_each = local.ids
  to       = z.each[each.key]
  id       = "${z.parent.id}:${each.value}"
}
import {
  to = module.child.z.inner
  id = z.parent.id
}
`})
	equal(t, imports(m), []string{
		`a.tf z.many["a \"b\""]`, "a.tf z.counted[0]", "a.tf z.each", "a.tf module.child.z.inner",
	})
	// An import that uses another resource's id holds it, for the imported resource.
	equal(t, uses(m, "z.parent"), []string{"a.tf:12 z.each", "a.tf:16 module.child"})
}

func TestImportTargetKeyIsAUse(t *testing.T) {
	m := load(t, map[string]string{
		"a.tf":      "import {\n  to = z.many[z.parent.id]\n  id = \"1\"\n}\n",
		"b.tf.json": `{"import": [{"to": "z.many[z.parent.id]", "id": "1"}, {"to": "z.many[", "id": "2"}, {"to": 3}]}`,
	})
	equal(t, uses(m, "z.parent"), []string{"a.tf:2 z.many", "b.tf.json:1 z.many"})
	equal(t, imports(m), []string{"a.tf z.many", "b.tf.json z.many", "b.tf.json ", "b.tf.json "})
}

func TestResourcesKeepSourceRanges(t *testing.T) {
	source := "# about a\r\nresource \"z\" \"a\" {\r\n  name = \"x\" # why\r\n}\r\n"
	m := load(t, map[string]string{"main.tf": source})
	r := m.Resources["z.a"]
	if r.Address != "z.a" || r.File.Name != "main.tf" || string(r.File.Source) != source || r.Range.Start.Line != 2 {
		t.Fatalf("resource = %+v", r)
	}
	value := r.Block.Body.Attributes["name"].Expr.Range()
	if got := value.SliceBytes(r.File.Source); string(got) != `"x"` {
		t.Errorf("expression bytes = %q", got)
	}
}

func TestOverrideFiles(t *testing.T) {
	m := load(t, map[string]string{
		"a_override.tf": `resource "z" "a" { name = z.b.id }` + "\n",
		"b.tf":          "resource \"z\" \"a\" {}\nresource \"z\" \"b\" {}\n",
		"override.tofu": `resource "z" "a" { note = "x" }` + "\n",
	})
	r := m.Resources["z.a"]
	if r.File.Name != "b.tf" || len(r.Overrides) != 2 ||
		r.Overrides[0].Name != "a_override.tf" || r.Overrides[1].Name != "override.tofu" {
		t.Fatalf("resource = %+v", r)
	}
	equal(t, uses(m, "z.b"), []string{"a_override.tf:1 z.a"})
}

func TestFileSelection(t *testing.T) {
	m := load(t, map[string]string{
		"net.tf":        `resource "z" "shadowed" {}`,
		"net.tofu":      `resource "z" "tofu" {}`,
		"gen.tf.json":   `{"resource":{"z":{"shadowed_json":{}}}}`,
		"gen.tofu.json": `{"resource":{"z":{"tofu_json":{}}}}`,
		"both.tf":       `resource "z" "native" {}`,
		"both.tf.json":  `{"resource":{"z":{"json":{}}}}`,
		".hidden.tf":    `not hcl {{{`,
		"main.tf~":      `not hcl {{{`,
		"notes.md":      `not hcl {{{`,
	})
	equal(t, fileNames(m), []string{"both.tf", "both.tf.json", "gen.tofu.json", "net.tofu"})
	equal(t, slices.Sorted(maps.Keys(m.Resources)), []string{"z.json", "z.native", "z.tofu", "z.tofu_json"})
}

func TestDirectoriesAreNotRead(t *testing.T) {
	dir := write(t, map[string]string{"net.tf": ""})
	for _, name := range []string{"child.tf", "net.tofu"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	m, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, fileNames(m), []string{"net.tf"})
}

func TestPipeIsRefused(t *testing.T) {
	dir := write(t, nil)
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.tf"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil || err.Error() != "pipe.tf: not a regular file" {
		t.Fatal(err)
	}
}

func TestJSON(t *testing.T) {
	m := load(t, map[string]string{
		"a.tf.json": `{
  "//": "${z.gone.id}",
  "resource": {"z": {"a": {
    "//": "${z.gone.id}",
    "name": "${z.gone.name}-x",
    "literal": "$${z.gone.id}",
    "plain": "z.gone",
    "depends_on": ["z.gone"],
    "lifecycle": {"replace_triggered_by": ["z.gone.id"]}
  }}},
  "locals": {"m": {"${z.gone.id}": [1, {"k": "${z.gone.id}"}]}},
  "output": {"o": {"value": "${z.a.id}", "depends_on": ["z.gone"]}},
  "moved": [{"from": "z.old", "to": "z.gone"}],
  "import": [
    {"to": "z.a", "id": "1"},
    {"to": "z.many[\"k\"]", "id": "${z.gone.id}"}
  ]
}
`,
	})
	equal(t, uses(m, "z.gone"), []string{
		"a.tf.json:5 z.a", "a.tf.json:8 z.a", "a.tf.json:9 z.a",
		"a.tf.json:11", "a.tf.json:12", "a.tf.json:16 z.many",
	})
	equal(t, uses(m, "z.a"), []string{"a.tf.json:12"})
	equal(t, imports(m), []string{"a.tf.json z.a", `a.tf.json z.many["k"]`})
	r := m.Resources["z.a"]
	if r.Block != nil || r.File.Body != nil || r.Range.Start.Line != 3 || len(r.File.Source) == 0 {
		t.Errorf("resource = %+v", r)
	}
}

func TestLoadErrors(t *testing.T) {
	const secret = "hunter2"
	for _, c := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"syntax", map[string]string{"bad.tf": "locals {\n  p = \"" + secret + "\" \"x\"\n}\n"}, "bad.tf:2: "},
		{"unterminated", map[string]string{"bad.tofu": "locals {\n  p = \"" + secret + "\n}\n"}, "bad.tofu:2: "},
		{"utf8", map[string]string{"bad.tf": "locals {\n  p = \"" + secret + "\xff\"\n}\n"}, "bad.tf:2: "},
		{"json syntax", map[string]string{"bad.tf.json": "{\n\"locals\": {\"p\": " + secret + "}}"}, "bad.tf.json:2: "},
		{"json root", map[string]string{"bad.tf.json": `"` + secret + `"`}, "bad.tf.json:1: "},
		{"json shape", map[string]string{"bad.tf.json": `{"resource": {"z": "` + secret + `"}}`}, "bad.tf.json:1: "},
		{"duplicate", map[string]string{
			"a.tf": `resource "z" "a" { p = "` + secret + `" }`,
			"b.tf": "\nresource \"z\" \"a\" {}",
		}, "b.tf:2: z.a is already declared at a.tf:1"},
		{"duplicate json", map[string]string{"a.tf.json": `{"resource":{"z":{"a":{},"a":{}}}}`}, "z.a is already declared"},
		{"orphan override", map[string]string{"override.tf": `resource "z" "a" {}`}, "override.tf:1: override of z.a, which is not declared"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(write(t, c.files))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error quotes a value: %v", err)
			}
		})
	}
}

func TestProviderAttributes(t *testing.T) {
	m := load(t, map[string]string{
		"providers.tf":    `provider "unifi" {}`,
		"providers.tofu":  `provider "unifi" { api_url = "https://unifi.example" }`,
		"auth.tf.json":    `{"provider":{"unifi":[{"api_key":"shadowed"},{"alias":"lab","site":"lab"}]}}`,
		"auth.tofu.json":  `{"provider":{"unifi":{"allow_insecure":true}}}`,
		"other.tf.json":   `{"provider":{"other":{"token":"x"}}}`,
		"aliased_only.tf": "provider \"unifi\" {\n  alias = \"two\"\n  username = \"u\"\n}",
	})
	got := slices.Sorted(maps.Keys(m.ProviderAttributes("unifi")))
	equal(t, got, []string{"allow_insecure", "api_url"})
}
