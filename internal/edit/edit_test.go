// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package edit

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/module"
	"oddparts.dev/ubitofu/internal/value"
)

func str(s string) value.Value   { return value.FromCty(cty.StringVal(s)) }
func num(n int64) value.Value    { return value.FromCty(cty.NumberIntVal(n)) }
func boolean(b bool) value.Value { return value.FromCty(cty.BoolVal(b)) }

func obj(kv ...any) value.Value {
	m := map[string]value.Value{}
	var name string
	for _, x := range kv {
		switch x := x.(type) {
		case string:
			name = x
		case value.Value:
			m[name] = x
		}
	}
	return value.Object(m)
}

func list(s ...string) value.Value {
	var out []value.Value
	for _, x := range s {
		out = append(out, str(x))
	}
	return value.List(out...)
}

func path(steps ...any) Path {
	var p Path
	for _, s := range steps {
		switch s := s.(type) {
		case string:
			p = append(p, Step{Name: s})
		case Step:
			p = append(p, s)
		}
	}
	return p
}

func ids(kv ...string) cty.Value {
	m := map[string]cty.Value{}
	for i := 0; i < len(kv); i += 3 {
		m[kv[i]] = cty.ObjectVal(map[string]cty.Value{kv[i+1]: cty.StringVal(kv[i+2])})
	}
	return cty.ObjectVal(m)
}

var testContext = &hcl.EvalContext{Variables: map[string]cty.Value{
	"data": cty.ObjectVal(map[string]cty.Value{"client": ids("a", "mac", "aa", "b", "mac", "bb", "c", "mac", "cc", "z", "mac", "zz")}),
	"net":  ids("lan", "id", "1", "iot", "id", "2", "n", "id", "3"),
	"var":  cty.ObjectVal(map[string]cty.Value{"x": cty.StringVal("v"), "s": cty.StringVal("hidden").Mark("sensitive")}),
}}

func load(t testing.TB, files map[string]string) *module.Module {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m, err := module.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func res(body string) string { return "resource \"t\" \"n\" {\n" + body + "}\n" }

// check compares the changed files; a refusal must leave none.
func check(t *testing.T, e *Editor, no *Refusal, out map[string]string, why string) {
	t.Helper()
	switch {
	case why != "" && (no == nil || !strings.Contains(no.Error(), why)):
		t.Fatalf("refusal = %v, want %q\n%s", no, why, e.Files())
	case why == "" && no != nil:
		t.Fatal(no)
	}
	got := e.Files()
	if len(got) != len(out) {
		t.Errorf("changed files %q, want %d", got, len(out))
	}
	for name, want := range out {
		if string(got[name]) != want {
			t.Errorf("%s:\n%s\nwant:\n%s\n%q", name, got[name], want, got[name])
		}
	}
}

func TestSet(t *testing.T) {
	old12 := obj("a", num(1), "b", num(2))
	for _, c := range []struct {
		name, in  string
		path      Path
		old, new  value.Value
		unordered bool
		out, why  string
	}{
		{
			name: "nested scalar keeps comments", in: "  # lead\n  v = {\n    # inner\n    start = \"a\", # first\n    stop  = \"b\"  // last\n  } # tail\n",
			old: obj("start", str("a"), "stop", str("b")), new: obj("start", str("a"), "stop", str("c")),
			out: "  # lead\n  v = {\n    # inner\n    start = \"a\", # first\n    stop  = \"c\"  // last\n  } # tail\n",
		},
		{name: "single line insert", in: "  v = { a = 1 }\n", old: obj("a", num(1)), new: obj("a", num(1), "b", str("x")), out: "  v = { a = 1, b = \"x\" }\n"},
		{name: "single line trailing comma", in: "  v = { a = 1, }\n", old: obj("a", num(1)), new: obj("a", num(1), "b", str("x")), out: "  v = { a = 1, b = \"x\" }\n"},
		{name: "empty object", in: "  v = {}\n", old: obj(), new: obj("b", str("x")), out: "  v = {\n    b = \"x\",\n  }\n"},
		{name: "insert after comment without comma", in: "  v = {\n    a = 1 # why\n  }\n", old: obj("a", num(1)), new: obj("a", num(1), "b", str("x")), out: "  v = {\n    a = 1 # why\n    b = \"x\"\n  }\n"},
		{name: "insert keeps comma style", in: "  v = {\n    a = 1,\n  }\n", old: obj("a", num(1)), new: obj("a", num(1), "b", str("x")), out: "  v = {\n    a = 1,\n    b = \"x\",\n  }\n"},
		{name: "remove member with its comment", in: "  v = {\n    a = 1, # why\n    b = 2\n  }\n", old: old12, new: obj("b", num(2)), out: "  v = {\n    b = 2\n  }\n"},
		{name: "remove from single line", in: "  v = { a = 1, b = 2 }\n", old: old12, new: obj("b", num(2)), out: "  v = { b = 2 }\n"},
		{name: "remove last from single line", in: "  v = { a = 1, b = 2 }\n", old: old12, new: obj("a", num(1)), out: "  v = { a = 1 }\n"},
		{name: "replace members on one line", in: "  v = { a = 1, b = 2 }\n", old: old12, new: obj("a", num(9), "c", num(3)), out: "  v = { a = 9, c = 3 }\n"},
		{name: "deep", in: "  v = {\n    x = {\n      y = true, # k\n    }\n  }\n", old: obj("x", obj("y", boolean(true))), new: obj("x", obj("y", boolean(false))), out: "  v = {\n    x = {\n      y = false, # k\n    }\n  }\n"},
		{name: "templates and emoji", in: "  v = \"a\"\n", old: str("a"), new: str("${x} %{y} \"q\" \\ 🏠\n"), out: "  v = \"$${x} %%{y} \\\"q\\\" \\\\ 🏠\\n\"\n"},
		{name: "references stay, element goes", in: "  v = [\n    data.client.a.mac, # living\n    data.client.b.mac, # bed\n  ]\n", old: list("aa", "bb"), new: list("bb"), out: "  v = [\n    data.client.b.mac, # bed\n  ]\n"},
		{
			name: "set keeps its order", in: "  v = [\n    data.client.a.mac, # living\n    data.client.b.mac # bed\n  ]\n", old: list("bb", "aa"), new: list("yy", "bb", "aa"), unordered: true,
			out: "  v = [\n    data.client.a.mac, # living\n    data.client.b.mac, # bed\n    \"yy\",\n  ]\n",
		},
		{name: "ordered insert", in: "  v = [\n    \"a\", # one\n    \"c\", # three\n  ]\n", old: list("a", "c"), new: list("a", "b", "c"), out: "  v = [\n    \"a\", # one\n    \"b\",\n    \"c\", # three\n  ]\n"},
		{
			name: "ordered move keeps reference and comment", in: "  v = [\n    data.client.a.mac, # living\n    data.client.b.mac, # bed\n  ]\n", old: list("aa", "bb"), new: list("bb", "aa"),
			out: "  v = [\n    data.client.b.mac, # bed\n    data.client.a.mac, # living\n  ]\n",
		},
		{name: "single line list", in: "  v = [\"a\", \"b\"]\n", old: list("a", "b"), new: list("a", "c"), out: "  v = [\"a\", \"c\"]\n"},
		{name: "swap last element", in: "  v = [\n    data.client.a.mac, # living\n    data.client.b.mac, # bed\n  ]\n", old: list("aa", "bb"), new: list("aa", "yy"), out: "  v = [\n    data.client.a.mac, # living\n    \"yy\",\n  ]\n"},
		{name: "every element changes", in: "  v = [\n    \"a\",\n    \"b\",\n  ]\n", old: list("a", "b"), new: list("c", "d"), out: "  v = [\n    \"c\",\n    \"d\",\n  ]\n"},
		{name: "empty list", in: "  v = []\n", old: list(), new: list("a"), out: "  v = [\n    \"a\",\n  ]\n"},
		{name: "heredoc", in: "  v = <<-EOT\n    one\n    two\n  EOT\n", old: str("one\ntwo\n"), new: str("one\n${three}\n"), out: "  v = <<-EOT\n    one\n    $${three}\n  EOT\n"},
		{name: "heredoc to plain", in: "  v = <<EOT\none\nEOT\n", old: str("one\n"), new: str("x"), out: "  v = \"x\"\n"},
		{name: "indented text leaves the heredoc", in: "  v = <<-EOT\n    one\n  EOT\n", old: str("one\n"), new: str(" x\n"), out: "  v = \" x\\n\"\n"},
		{name: "crlf", in: "  v = {\r\n    a = 1\r\n  }\r\n", old: obj("a", num(1)), new: obj("a", num(2)), out: "  v = {\r\n    a = 2\r\n  }\r\n"},
		{name: "crlf insert", in: "  v = {\r\n    a = 1\r\n  }\r\n", old: obj("a", num(1)), new: obj("a", num(1), "b", num(2)), out: "  v = {\r\n    a = 1\r\n    b = 2\r\n  }\r\n"},
		{name: "negative number", in: "  v = -1\n", old: num(-1), new: num(2), out: "  v = 2\n"},
		{name: "unformatted file stays so", in: "  v   =   1\n  w =    2\n", old: num(1), new: num(3), out: "  v   =   3\n  w =    2\n"},
		{name: "absent argument", in: "  w = 1\n", old: value.Null(), new: str("x"), out: "  w = 1\n  v = \"x\"\n"},
		{name: "absent member", in: "  v = {\n    a = 1\n  }\n", path: path("v", "b"), old: value.Null(), new: num(2), out: "  v = {\n    a = 1\n    b = 2\n  }\n"},
		{
			name: "member of a list element", in: "  v = [\n    { name = \"ng\", ch = 1 },\n    { name = \"na\", ch = 36 },\n  ]\n", path: path("v", Step{Key: "name", Is: str("na")}, "ch"), old: num(36), new: num(44),
			out: "  v = [\n    { name = \"ng\", ch = 1 },\n    { name = \"na\", ch = 44 },\n  ]\n",
		},
		{
			name: "keyed block", in: "  port {\n    index = 2\n    name  = \"b\"\n  }\n  port {\n    index = 1\n    name  = \"a\" # cam\n  }\n", path: path("port", Step{Key: "index", Is: num(1)}, "name"), old: str("a"), new: str("z"),
			out: "  port {\n    index = 2\n    name  = \"b\"\n  }\n  port {\n    index = 1\n    name  = \"z\" # cam\n  }\n",
		},
		{
			name: "new keyed block", in: "  port {\n    index = 1\n  }\n  x = 1\n", path: path("port", Step{Key: "index", Is: num(2)}), old: value.Null(), new: obj("name", str("b"), "index", num(2), "gone", value.Null()),
			out: "  port {\n    index = 1\n  }\n\n  port {\n    index = 2\n    name  = \"b\"\n  }\n  x = 1\n",
		},
		{
			name: "first keyed block", in: "  x = 1\n", path: path("port", Step{Key: "index", Is: num(2)}), old: value.Null(), new: obj("index", num(2)),
			out: "  x = 1\n  port {\n    index = 2\n  }\n",
		},
		{name: "reference moves to the object that has the value", in: "  v = net.lan.id # lan\n", old: str("1"), new: str("2"), out: "  v = net.iot.id # lan\n"},
		{name: "reference falls back to the value", in: "  v = net.lan.id\n", old: str("1"), new: str("9"), out: "  v = \"9\"\n"},
		{name: "data reference", in: "  v = data.client.a.mac\n", old: str("aa"), new: str("bb"), out: "  v = data.client.b.mac\n"},
		{name: "already so", in: "  v = data.client.a.mac\n", old: str("aa"), new: str("aa")},

		{name: "conditional", in: "  v = true ? 1 : 2\n", old: num(1), new: num(3), why: "computed by an expression. Set it to 3 by hand"},
		{name: "function", in: "  v = upper(\"a\")\n", old: str("A"), new: str("b"), why: "computed by an expression"},
		{name: "local", in: "  v = [local.x]\n", old: list("a"), new: list("q"), why: "computed by an expression"},
		{name: "variable", in: "  v = var.x\n", old: str("v"), new: str("q"), why: "computed by an expression"},
		{name: "sensitive variable", in: "  v = var.s\n", old: str("hidden"), new: str("q"), why: "computed by an expression"},
		{name: "interpolation", in: "  v = \"x-${data.client.a.mac}\"\n", old: str("x-aa"), new: str("q"), why: "the string contains ${...}"},
		{name: "wrapped", in: "  v = \"${data.client.a.mac}\"\n", old: str("aa"), new: str("q"), why: "the string contains ${...}"},
		{name: "heredoc interpolation", in: "  v = <<EOT\n${var.x}\nEOT\n", old: str("v\n"), new: str("q\n"), why: "the string contains ${...}"},
		{name: "computed key", in: "  v = { (data.client.a.mac) = 1 }\n", old: obj("aa", num(1)), new: obj("aa", num(2)), why: "the object has a computed key"},
		{name: "stale code", in: "  v = 1\n", old: num(2), new: num(3), why: "does not give the expected old value"},
		{name: "marker", in: "  v = <<EOT\none\nEOT\n", old: str("one\n"), new: str("EOT\n"), why: "the new text contains the heredoc marker EOT"},
		{name: "secret", in: "  v = \"old-pw\"\n", old: value.Secret(str("old-pw")), new: value.Secret(str("new-pw")), why: "Set it to (sensitive) by hand"},
		{name: "for_each", in: "  for_each = {}\n  v = 1\n", old: num(1), new: num(2), why: "t.n uses for_each. Edit the collection it reads."},
		{name: "count", in: "  count = 1\n  v = 1\n", old: num(1), new: num(2), why: "t.n uses count. Edit the collection it reads."},
		{name: "dynamic", in: "  dynamic \"port\" {\n    for_each = []\n    content {}\n  }\n", path: path("port", Step{Key: "index", Is: num(1)}, "name"), old: str("a"), new: str("b"), why: "port blocks come from a dynamic block"},
		{name: "comment in a one-line list", in: "  v = [\"a\" /* why */, \"b\"]\n", old: list("a", "b"), new: list("b", "c"), why: "cannot rewrite this layout safely"},
		// The result is checked: here the block can no longer be found by its old key.
		{name: "wrong result", in: "  port {\n    index = 1\n  }\n", path: path("port", Step{Key: "index", Is: num(1)}, "index"), old: num(1), new: num(2), why: "did not give the expected value"},
		{name: "not written", in: "  w = 1\n", path: path("v", "a"), old: str("a"), new: str("b"), why: "not written in the code"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := New(load(t, map[string]string{"a.tf": res(c.in)}), testContext)
			if c.path == nil {
				c.path = path("v")
			}
			// References are only retargeted to objects the module declares.
			if strings.Contains(c.name, "reference") {
				e = New(load(t, map[string]string{"a.tf": res(c.in), "b.tf": "resource \"net\" \"lan\" {}\nresource \"net\" \"iot\" {}\ndata \"client\" \"a\" {}\ndata \"client\" \"b\" {}\n"}), testContext)
			}
			if c.name == "data reference" || c.name == "already so" {
				e = New(load(t, map[string]string{"a.tf": res(c.in), "b.tf": "data \"client\" \"a\" {}\ndata \"client\" \"b\" {}\n"}), testContext)
			}
			no := e.Set("t.n", Change{Path: c.path, Old: c.old, New: c.new, Unordered: c.unordered})
			want := map[string]string{}
			if c.out != "" {
				want["a.tf"] = res(c.out)
			}
			check(t, e, no, want, c.why)
			if no != nil && (strings.Contains(no.Error(), "hidden") || strings.Contains(no.Error(), "-pw")) {
				t.Error("the refusal shows a secret:", no)
			}
		})
	}
}

func TestRemove(t *testing.T) {
	for _, c := range []struct {
		name, in string
		path     Path
		old      value.Value
		out, why string
	}{
		{name: "argument with its comment", in: "  v = 1 # why\n  w = 2\n", path: path("v"), old: num(1), out: "  w = 2\n"},
		{name: "member", in: "  v = { a = 1, b = 2 }\n", path: path("v", "b"), old: num(2), out: "  v = { a = 1 }\n"},
		{name: "list element", in: "  v = [\n    { k = 1 }, # one\n    { k = 2 },\n  ]\n", path: path("v", Step{Key: "k", Is: num(1)}), old: obj("k", num(1)), out: "  v = [\n    { k = 2 },\n  ]\n"},
		{name: "last list element", in: "  v = [{ k = 1 }, { k = 2 }]\n", path: path("v", Step{Key: "k", Is: num(2)}), old: obj("k", num(2)), out: "  v = [{ k = 1 }]\n"},
		{name: "keyed block", in: "  # cam\n  port {\n    index = 1\n  }\n  port {\n    index = 2\n  }\n", path: path("port", Step{Key: "index", Is: num(1)}), old: obj("index", num(1), "speed", num(10)), out: "  port {\n    index = 2\n  }\n"},
		{name: "block that differs", in: "  port {\n    index = 1\n  }\n", path: path("port"), old: obj("index", num(2)), why: "expected old value"},
		{name: "not written", in: "  w = 2\n", path: path("v"), old: num(1), why: "not written"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := New(load(t, map[string]string{"a.tf": res(c.in)}), testContext)
			want := map[string]string{}
			if c.out != "" {
				want["a.tf"] = res(c.out)
			}
			check(t, e, e.Remove("t.n", Change{Path: c.path, Old: c.old}), want, c.why)
		})
	}
}

func TestAddressRefusals(t *testing.T) {
	files := map[string]string{
		"a.tf":          "resource \"t\" \"n\" {\n  v = 1\n}\nresource \"t\" \"o\" {\n  v = 1\n  w = 1\n}\nmodule \"m\" {\n  source = \"./m\"\n}\n",
		"b.tf.json":     `{"resource":{"t":{"j":{"v":1}}},"import":{"to":"t.n","id":"1"}}`,
		"c_override.tf": "resource \"t\" \"o\" {\n  v = 2\n}\n",
	}
	change := Change{Path: path("v"), Old: num(1), New: num(2)}
	for address, why := range map[string]string{
		"t.j":          "b.tf.json:1: not changed: ubitofu does not edit JSON configuration.",
		"t.o":          "a.tf:4: not changed: t.o is also set in an override file (c_override.tf).",
		"module.m.t.n": "a.tf:8: not changed: module.m.t.n is in a module.",
		"t.gone":       "not changed: t.gone is not declared.",
		`t.n["k"]`:     "is not declared",
	} {
		e := New(load(t, files), testContext)
		check(t, e, e.Set(address, change), nil, why)
	}
	e := New(load(t, files), testContext)
	if no := e.Set("t.o", Change{Path: path("w"), Old: num(1), New: num(2)}); no != nil {
		t.Error("an argument the override leaves alone:", no)
	}
	for address, why := range map[string]string{
		"t.j": "not deleted: ubitofu does not edit JSON",
		"t.o": "not deleted: t.o is also set in an override file",
		"t.n": "b.tf.json:1: not deleted: ubitofu does not edit JSON",
	} {
		e := New(load(t, files), testContext)
		no := e.DeleteResource(address)
		if len(no) != 1 {
			t.Fatal(address, no)
		}
		check(t, e, no[address], nil, why)
	}
}

func TestSeveralEdits(t *testing.T) {
	src := "resource \"t\" \"a\" {\n  v = \"a\"\n  w = \"b\"\n  m = {\n    x = 1\n  }\n}\n\n# about b\nresource \"t\" \"b\" {\n  v = 1\n}\n\nresource \"t\" \"c\" {\n  v = 1\n}\n"
	e := New(load(t, map[string]string{"a.tf": src}), testContext)
	for _, c := range []Change{
		{Path: path("v"), Old: str("a"), New: str("a much longer value")},
		{Path: path("w"), Old: str("b"), New: str("")},
		{Path: path("m", "y"), Old: value.Null(), New: num(2)},
		{Path: path("m", "z"), Old: value.Null(), New: num(3)},
	} {
		if no := e.Set("t.a", c); no != nil {
			t.Fatal(no)
		}
	}
	if no := e.Set("t.a", Change{Path: path("v"), Old: str("a"), New: str("again")}); no == nil || !strings.Contains(no.Why, "overlaps") {
		t.Fatal("second change of one value:", no)
	}
	// The last two blocks both reach for the blank line between them.
	if no := e.DeleteResource("t.b", "t.c"); no != nil {
		t.Fatal(no)
	}
	check(t, e, nil, map[string]string{"a.tf": "resource \"t\" \"a\" {\n  v = \"a much longer value\"\n  w = \"\"\n  m = {\n    x = 1\n    y = 2\n    z = 3\n  }\n}\n"}, "")
}

func TestDeleteBesideEdit(t *testing.T) {
	src := "# header\n\n# about a\nresource \"t\" \"a\" {\n  x = 1\n} # end a\nresource \"t\" \"b\" {\n  x   =   1\n}\nimport {\n  to = t.a\n  id = \"1\"\n}\n"
	e := New(load(t, map[string]string{"a.tf": src, "i.tf": "import {\n  to = t.a[\"k\"]\n  id = \"2\"\n}\nmoved {\n  from = t.z\n  to   = t.a\n}\n"}), testContext)
	if no := e.Set("t.b", Change{Path: path("x"), Old: num(1), New: num(2)}); no != nil {
		t.Fatal(no)
	}
	if no := e.DeleteResource("t.a"); no != nil {
		t.Fatal(no)
	}
	check(t, e, nil, map[string]string{
		"a.tf": "# header\n\nresource \"t\" \"b\" {\n  x   =   2\n}\n",
		"i.tf": "moved {\n  from = t.z\n  to   = t.a\n}\n",
	}, "")
}

func TestDangling(t *testing.T) {
	files := map[string]string{
		"a.tf": "resource \"z\" \"gone\" {}\n\nresource \"z\" \"user\" {\n  v = [z.gone.id]\n}\n",
		"b.tf": "output \"o\" {\n  value = z.user.id\n}\n",
	}
	e := New(load(t, files), &hcl.EvalContext{Variables: map[string]cty.Value{"z": ids("gone", "id", "g")}})
	no := e.DeleteResource("z.gone", "z.user")
	if len(no) != 2 {
		t.Fatal(no)
	}
	check(t, e, no["z.user"], nil, "b.tf:2")
	check(t, e, no["z.gone"], nil, "a.tf:1: not deleted: z.gone was deleted in UniFi but is still used at a.tf:4. Remove those uses first.")

	// Deleting the user too, or dropping its use first, frees the object.
	delete(files, "b.tf")
	e = New(load(t, files), testContext)
	if no := e.DeleteResource("z.gone", "z.user"); no != nil {
		t.Fatal(no)
	}
	check(t, e, nil, map[string]string{"a.tf": ""}, "")

	e = New(load(t, files), &hcl.EvalContext{Variables: map[string]cty.Value{"z": ids("gone", "id", "g")}})
	if no := e.Set("z.user", Change{Path: path("v"), Old: list("g"), New: list()}); no != nil {
		t.Fatal(no)
	}
	if no := e.DeleteResource("z.gone"); no != nil {
		t.Fatal(no)
	}
	check(t, e, nil, map[string]string{"a.tf": "resource \"z\" \"user\" {\n  v = []\n}\n"}, "")

	files["j.tf.json"] = `{"output":{"o":{"value":"${z.gone.id}"}}}`
	e = New(load(t, files), testContext)
	no = e.DeleteResource("z.gone", "z.user")
	if len(no) != 1 {
		t.Fatal(no)
	}
	if !strings.Contains(no["z.gone"].Why, "j.tf.json:1") {
		t.Error(no["z.gone"])
	}
}

// A splice that damages a neighbour is caught even when the changed setting is right.
func TestCommitChecksNeighbours(t *testing.T) {
	src := res("  v = 1\n  w = 2\n")
	e := New(load(t, map[string]string{"a.tf": src}), testContext)
	f := e.files["a.tf"]
	at := strings.Index(src, "  v")
	for name, p := range map[string]patch{
		"eats the next line":    {at, strings.Index(src, "}"), ""},
		"changes the next line": {at, strings.Index(src, "}"), "  w = 3\n"},
		"adds beside it":        {at, at, "  u = 1\n"},
	} {
		no := e.commit(map[*file][]patch{f: {p}}, e.around("t.n", path("v")), func(map[*file]*hclsyntax.Body) bool { return true }, &Refusal{Why: "bug"})
		if no == nil {
			t.Error("accepted a splice that", name)
		}
	}
	check(t, e, nil, map[string]string{}, "")
}

// Below Path[0], only the targeted item may change.
func TestCommitChecksSiblings(t *testing.T) {
	list := "  v = [\n    { k = 1 },\n    { k = 2 },\n  ]\n"
	object := "  v = {\n    a = 1\n    b = 2\n  }\n"
	blocks := "  port {\n    index = 1\n    name  = \"a\"\n  }\n  port {\n    index = 2\n  }\n"
	first := Step{Key: "index", Is: num(1)}
	for _, c := range []struct {
		name, in, from, to string
		path               Path
	}{
		{"removes a list element", list, "    { k = 2 },\n", "", path("v", Step{Key: "k", Is: num(1)})},
		{"changes a list element", list, "{ k = 2 }", "{ k = 3 }", path("v", Step{Key: "k", Is: num(1)})},
		{"loses a comma", "  v = [{ k = 1 }, net.lan.id, -1]\n", ", -1", " -1", path("v", Step{Key: "k", Is: num(1)})},
		{"removes an object member", object, "    b = 2\n", "", path("v", "a")},
		{"removes a same-named block", blocks, "  port {\n    index = 2\n  }\n", "", path("port", first, "name")},
		{"changes a same-named block", blocks, "index = 2", "index = 3", path("port", first, "name")},
		{"removes an argument of the block", blocks, "    index = 1\n    name", "    name", path("port", first, "name")},
		{"adds an argument to the block", blocks, "    name", "    x     = 1\n    name", path("port", first, "name")},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := res(c.in)
			e := New(load(t, map[string]string{"a.tf": src}), testContext)
			at := strings.Index(src, c.from)
			p := patch{at, at + len(c.from), c.to}
			no := e.commit(map[*file][]patch{e.files["a.tf"]: {p}}, e.around("t.n", c.path),
				func(map[*file]*hclsyntax.Body) bool { return true }, &Refusal{Why: "bug"})
			check(t, e, no, map[string]string{}, "bug")
		})
	}
}

func TestAppend(t *testing.T) {
	e := New(load(t, map[string]string{"a.tf": "resource \"t\" \"a\" {}\r\n", "b.tofu": ""}), testContext)
	if no := e.Append("a.tf", []byte("resource \"t\" \"b\" {\n  v = 1\n}\n")); no != nil {
		t.Fatal(no)
	}
	if no := e.Append("new.tf", []byte("variable \"p\" {\n  sensitive = true\n}\n")); no != nil {
		t.Fatal(no)
	}
	if no := e.Append("new.tf", []byte("resource \"t\" \"c\" {}\n")); no != nil {
		t.Fatal(no)
	}
	for _, c := range [][2]string{
		{"new.tf", "resource \"t\" \"c\" {}"},
		{"new.tf", "resource \"t\" \"a\" {}"},
		{"new.tf", "resource {"},
		{"x.tf.json", "{}"},
		{"../x.tf", ""},
		{"b.tf", "locals {}"},
	} {
		if no := e.Append(c[0], []byte(c[1])); no == nil {
			t.Error("accepted", c)
		}
	}
	check(t, e, nil, map[string]string{
		"a.tf":   "resource \"t\" \"a\" {}\r\n\r\nresource \"t\" \"b\" {\r\n  v = 1\r\n}\r\n",
		"new.tf": "variable \"p\" {\n  sensitive = true\n}\n\nresource \"t\" \"c\" {}\n",
	}, "")
}

func FuzzSet(f *testing.F) {
	for _, s := range []string{"", "a", "${x}", "%{if}", "$${", "$", "%%{", `"`, `\`, "\\${", "a\nb\n", "\r\n", "\t x\n", " x\n\n", "EOT\n", "é\u0301", "\x00\x7f", "\u2028🏠"} {
		f.Add(s, s+"${")
	}
	const src = "resource \"t\" \"n\" {\n  a = \"old\" # keep\n  b = <<-EOT\n    old\n  EOT\n  c = <<EOT\nold\nEOT\n  d = [\"old\", \"two\"]\n  e = { \"old\" = \"old\" }\n  g = [\n    \"old\",\n  ]\n}\n"
	m := load(f, map[string]string{"a.tf": src})
	f.Fuzz(func(t *testing.T, x, y string) {
		s, k := str(x), cty.StringVal(y).AsString()
		e := New(m, testContext)
		for _, c := range []Change{
			{Path: path("a"), Old: str("old"), New: s},
			{Path: path("b"), Old: str("old\n"), New: s},
			{Path: path("c"), Old: str("old\n"), New: s},
			{Path: path("d"), Old: list("old", "two"), New: list("two", x, y)},
			{Path: path("e"), Old: obj("old", str("old")), New: obj(k, s)},
			{Path: path("g"), Old: list("old"), New: list(x, y)},
			{Path: path("h"), Old: value.Null(), New: s},
		} {
			no := e.Set("t.n", c)
			// HCL holds only UTF-8, so other bytes are refused.
			if no == nil || strings.Contains(no.Why, "heredoc marker") || !utf8.ValidString(x) || !utf8.ValidString(y) {
				continue
			}
			t.Errorf("%v to %q, %q: %v", c.Path, x, y, no)
		}
		// Set has already evaluated each value; the comment must have survived.
		if out := e.Files()["a.tf"]; out != nil && !strings.Contains(string(out), "# keep") {
			t.Errorf("lost a comment:\n%s", out)
		}
	})
}

// FuzzSource edits arbitrary code: no panic, what is accepted still parses, and
// the settings and resource beside it keep their values and comments.
func FuzzSource(f *testing.F) {
	for _, s := range []string{
		"v = [1, 2]", "v = [\n1, # a\n/* b */ 2 ]", "v = {a=1,\n b = [\"a\"] }", "v = <<E\n1\nE", "v = [1\n, 2]", "v = [\n  1, 2,\n  3]",
		"v {\n}\nv {\n  k = 1\n}", "v = {\r\n  a = 1 }", "v = [(1), -2, net.lan.id]", "# c\nv = 1 /* d\n */ # e",
		"v = [1, # a\n  2, # b\n]", "v = [\n  [1], # a\n  { q = 2 }, 1 # b\n]", "v = { a = 1, # x\n  b = 2, c = 3 }", "v = {\n  a = 1 /* x */, b = [\n    1] # y\n}",
		"v = [ /* e */ ]", "v = [\n  # nothing\n]", "v = {\n}", "v = [1, 2, # t\n  # u\n]", "v = [1 /* a */\n]", "v = { a = [1, 2], b = { c = \"d\" } } # z",
		"v = { a = <<E\n1\nE\n}", "v = [{ k = 1 }, { k = 2 }]", "v = [\n  { k = 0 }, # a\n  { k = 1, y = 2 }, # b\n  { k = 2 },\n  net.lan.id,\n]", "v = [{ k = 2 }, { k = 1 }, -1]",
		"v {\n  k = 2\n}\nv {\n  k = 1\n}\n# c\nv {\n  k = 3 # d\n}", "v = {\n  a = 1,\n  b = [1], # c\n}", "v = [\n  { k = 2 }, # a\n  { k = 1 } ]", "v = [{ k = 1 } /* c */,\n]", "v = [<<E\n1\nE\n, \"2\"]", "v = [\n  <<E\n1\nE\n]", "  v   = [\n    1, 2\n  ]",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, body string) {
		dir := t.TempDir()
		src := res("  before = \"b\" # before\n"+body+"\n  after = \"a\" # after\n") + "# z\nresource \"t\" \"z\" {\n  k = \"z\" # next\n}\n"
		if err := os.WriteFile(filepath.Join(dir, "a.tf"), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := module.Load(dir)
		if err != nil || m.Resources["t.n"] == nil || lost([]byte(src), true) != "" {
			t.Skip()
		}
		// What the code gives now, and a few things it could give instead.
		old := value.Null()
		e := New(m, testContext)
		if a := m.Resources["t.n"].Block.Body.Attributes["v"]; a != nil {
			v, ok := e.eval(a.Expr)
			if !ok {
				t.Skip()
			}
			old = value.FromCty(v)
		}
		news := []value.Value{str("q"), list(), list("q"), obj("q", num(1)), value.Null()}
		if el := old.Elements(); len(el) > 0 {
			news = append(news, value.List(el[1:]...), value.List(append(el[1:], str("q"), el[0])...))
		}
		if members := old.Members(); len(members) > 0 {
			for name := range members {
				delete(members, name)
				break
			}
			members["q"] = num(1)
			news = append(news, value.Object(members))
		}
		intact := func(e *Editor, next bool) {
			t.Helper()
			for name, out := range e.Files() {
				if _, ok := parse(name, out); !ok {
					t.Errorf("does not parse:\n%q", out)
				} else if what := lost(out, next); what != "" {
					t.Errorf("changed %s:\n%q", what, out)
				}
			}
		}
		for _, v := range news {
			for _, unordered := range []bool{false, true} {
				e := New(m, testContext)
				refused := func(no *Refusal) {
					if no != nil && strings.Contains(no.Why, "bug") {
						t.Errorf("%q old %v new %v unordered %v: %v", body, old, v, unordered, no)
					}
				}
				refused(e.Set("t.n", Change{Path: path("v"), Old: old, New: v, Unordered: unordered}))
				intact(e, true)
				refused(e.Set("t.n", Change{Path: path("w", Step{Key: "k", Is: num(9)}), Old: value.Null(), New: obj("k", num(9))}))
				intact(e, true)
				refused(e.Remove("t.n", Change{Path: path("v", Step{Key: "k", Is: num(1)}), Old: obj("k", num(1))}))
				intact(e, true)
				for _, no := range e.DeleteResource("t.z") {
					refused(no)
				}
				intact(e, false)
			}
		}
		_ = e.Remove("t.n", Change{Path: path("v"), Old: old})
		intact(e, true)
		e.DeleteResource("t.n", "t.z")
		e.Files()
		// One change below v leaves the other elements, members and blocks alone.
		one := Step{Key: "k", Is: num(1)}
		for _, change := range []func(*Editor) *Refusal{
			func(e *Editor) *Refusal { return e.Remove("t.n", Change{Path: path("v", one), Old: obj("k", num(1))}) },
			func(e *Editor) *Refusal {
				return e.Set("t.n", Change{Path: path("v", one, "x"), Old: value.Null(), New: str("q")})
			},
			func(e *Editor) *Refusal {
				return e.Set("t.n", Change{Path: path("v", "q"), Old: value.Null(), New: str("q")})
			},
		} {
			e := New(m, testContext)
			no := change(e)
			if no != nil && strings.Contains(no.Why, "bug") {
				t.Errorf("%q: %v", body, no)
			}
			if out := e.Files()["a.tf"]; out != nil && others(e, out) != others(e, []byte(src)) {
				t.Errorf("changed a sibling:\n%q", out)
			}
		}
	})
}

// lost names the first neighbour of t.n's v that out no longer holds as written.
// next says whether the resource after t.n should still be there.
func lost(out []byte, next bool) string {
	body, ok := parse("a.tf", out)
	if !ok {
		return "the syntax"
	}
	want := []struct{ address, name, value, comment string }{
		{"t.n", "before", "b", "# before"}, {"t.n", "after", "a", "# after"}, {"t.z", "k", "z", "# next"},
	}
	if !next {
		want = want[:2]
	}
	for _, w := range want {
		r := resourceBody(body, w.address)
		if r == nil || r.Attributes[w.name] == nil {
			return w.address + " " + w.name
		}
		a := r.Attributes[w.name]
		line, _, _ := strings.Cut(string(out[a.SrcRange.End.Byte:]), "\n")
		if v, diags := a.Expr.Value(nil); diags.HasErrors() || !v.RawEquals(cty.StringVal(w.value)) || strings.TrimSpace(line) != w.comment {
			return w.address + " " + w.name
		}
	}
	return ""
}

// others is the text, spaces aside, of what sits beside k = 1, x and q in v.
func others(e *Editor, src []byte) string {
	body, ok := parse("a.tf", src)
	if !ok {
		return "does not parse"
	}
	var out []string
	keep := func(r hcl.Range) {
		out = append(out, strings.Join(strings.Fields(string(src[r.Start.Byte:r.End.Byte])), ""))
	}
	one := Step{Key: "k", Is: num(1)}
	members := func(x hclsyntax.Expression, skip string) {
		if o, ok := x.(*hclsyntax.ObjectConsExpr); ok {
			for _, item := range o.Items {
				if name, ok := keyOf(item.KeyExpr); !ok || name != skip {
					keep(hcl.RangeBetween(item.KeyExpr.Range(), item.ValueExpr.Range()))
				}
			}
		}
	}
	r := resourceBody(body, "t.n")
	if a := r.Attributes["v"]; a != nil {
		members(a.Expr, "q")
		if tuple, ok := a.Expr.(*hclsyntax.TupleConsExpr); ok {
			for _, element := range tuple.Exprs {
				if e.elementHasKey(element, one) {
					// Only its x may change, and it may go altogether.
					continue
				}
				keep(element.Range())
			}
		}
	}
	for _, b := range r.Blocks {
		if b.Type != "v" || e.blockHasKey(b, one) {
			continue
		}
		// A sole block may gain q, so take it item by item.
		out = append(out, "v {")
		for _, name := range slices.Sorted(maps.Keys(b.Body.Attributes)) {
			if name != "q" {
				keep(b.Body.Attributes[name].SrcRange)
			}
		}
		for _, inner := range b.Body.Blocks {
			keep(inner.Range())
		}
	}
	return strings.Join(out, "\n")
}
