// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"oddparts.dev/ubitofu/internal/config"
	"oddparts.dev/ubitofu/internal/controller"
	"oddparts.dev/ubitofu/internal/module"
	"oddparts.dev/ubitofu/internal/policy"
)

// The tests run this test binary as tofu. It plans the module in its working
// directory against the world the file named by worldEnv describes, so that a
// second run sees what the first one wrote.
const worldEnv = "UBITOFU_TEST_WORLD"

type object = map[string]any

type world struct {
	State, Live map[string]object // by address; a missing Live is deleted in UniFi
	Data        map[string]object
	Reads       map[string]object // what an import reads, by id
	Refuse      []string          // ids the provider will not import
	Variables   map[string]struct {
		Value     any
		Sensitive bool
	}
	Now string // what plantimestamp gives
	// The tofu command that fails; "hang" and "hang-import" are plans that wait,
	// and "dies-at-import" fails every plan from the first import on.
	Fail string
}

const schemaJSON = `{"format_version":"1.0","provider_schemas":{"example/unifi":{"resource_schemas":{
"unifi_firewall_group":{"version":0,"block":{"attributes":{
 "id":{"type":"string","computed":true},"site":{"type":"string","optional":true,"computed":true},
 "name":{"type":"string","required":true},"type":{"type":"string","optional":true,"computed":true},
 "note":{"type":"string","optional":true},"members":{"type":["set","string"],"optional":true}}}},
"unifi_wlan":{"version":0,"block":{"attributes":{
 "id":{"type":"string","computed":true},"name":{"type":"string","required":true},
 "passphrase":{"type":"string","optional":true,"sensitive":true},"network_id":{"type":"string","optional":true},
 "hide_ssid":{"type":"bool","optional":true}}}},
"unifi_device":{"version":0,"block":{"attributes":{
 "id":{"type":"string","computed":true},"mac":{"type":"string","required":true},
 "name":{"type":"string","optional":true,"computed":true},"uptime":{"type":"number","computed":true},
 "stats":{"computed":true,"nested_type":{"nesting_mode":"single","attributes":{"rx":{"type":"number","computed":true}}}}},
 "block_types":{"port_override":{"nesting_mode":"set","block":{"attributes":{
  "index":{"type":"number","required":true},"name":{"type":"string","optional":true},
  "poe_mode":{"type":"string","optional":true,"computed":true},"state":{"type":"string","computed":true}}}}}}},
"unifi_firewall_policy":{"version":0,"block":{"attributes":{"id":{"type":"string","computed":true},
 "name":{"type":"string","required":true},"index":{"type":"number","computed":true},
 "source":{"type":["object",{"zone_id":"string"}],"computed":true},
 "destination":{"type":["object",{"zone_id":"string"}],"computed":true}}}},
"unifi_firewall_policy_order":{"version":0,"block":{"attributes":{"id":{"type":"string","computed":true},
 "source_zone_id":{"type":"string","required":true},"destination_zone_id":{"type":"string","required":true},
 "before_predefined_ids":{"type":["list","string"],"optional":true},
 "after_predefined_ids":{"type":["list","string"],"optional":true}}}},
"random_pet":{"version":0,"block":{"attributes":{"length":{"type":"number","optional":true,"computed":true}}}},
"unifi_site":{"version":0,"block":{"attributes":{"id":{"type":"string","computed":true},
 "name":{"type":"string","optional":true,"computed":true},"description":{"type":"string","required":true}}}},
"unifi_network":{"version":0,"block":{"attributes":{"id":{"type":"string","computed":true},
 "name":{"type":"string","required":true},"vlan":{"type":"number","optional":true}}}},
"unifi_setting":{"version":0,"block":{"attributes":{"id":{"type":"string","computed":true},
 "site":{"type":"string","optional":true,"computed":true},
 "mgmt":{"optional":true,"computed":true,"nested_type":{"nesting_mode":"single","attributes":{
  "led_enabled":{"type":"bool","optional":true},"ssh_password":{"type":"string","optional":true,"sensitive":true}}}}}}}
}}}}`

func TestMain(m *testing.M) {
	if path := os.Getenv(worldEnv); path != "" {
		os.Exit(fakeTofu(path, os.Args[1:]))
	}
	if dir := os.Getenv(killEnv); dir != "" {
		killedRun(dir)
	}
	os.Exit(m.Run())
}

func fakeTofu(path string, args []string) int {
	data, err := os.ReadFile(path)
	var w world
	if err != nil || json.Unmarshal(data, &w) != nil {
		return 9
	}
	command := args[0]
	if w.Fail == command {
		fmt.Fprintf(os.Stderr, "Error: %s broke\n", command)
		return 1
	}
	switch command {
	case "providers":
		_, _ = io.WriteString(os.Stdout, schemaJSON)
	case "plan":
		return w.planTo(path, args)
	case "show":
		plan, err := os.ReadFile(args[len(args)-1])
		if err != nil {
			return 9
		}
		_, _ = os.Stdout.Write(plan)
	}
	return 0
}

func (w world) planTo(path string, args []string) int {
	_, err := os.Stat("ubitofu-imports.tf")
	imports := err == nil
	if w.Fail == "hang" || w.Fail == "hang-import" && imports {
		_ = os.WriteFile(path+".planning", nil, 0o600)
		time.Sleep(time.Minute)
	}
	kind := "plan"
	if imports {
		kind = "import"
	}
	ran, _ := os.ReadFile(path + ".plans")
	ran = append(ran, kind+"\n"...)
	_ = os.WriteFile(path+".plans", ran, 0o600)
	if w.Fail == "dies-at-import" && strings.Contains(string(ran), "import") {
		fmt.Fprintln(os.Stderr, "Error: the controller is gone")
		return 1
	}
	if w.Fail == "import" && imports {
		fmt.Fprintln(os.Stderr, "Error: import broke")
		return 2
	}
	generates := slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "-generate-config-out=") })
	plan, err := w.plan(generates)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		return 1
	}
	data, err := planFile(plan)
	if err == nil {
		err = os.WriteFile(strings.TrimPrefix(args[len(args)-1], "-out="), data, 0o600)
	}
	if err != nil {
		return 9
	}
	return 0
}

// planFile serializes the fake plan directly as JSON.
func planFile(plan object) ([]byte, error) {
	return json.Marshal(plan)
}

// plan is what a refreshed plan of the module in this directory would show.
func (w world) plan(generates bool) (object, error) {
	m, err := module.Load(".")
	if err != nil {
		return nil, err
	}
	var schema struct {
		Schemas map[string]struct {
			Resources map[string]struct {
				Block struct {
					Attributes map[string]struct {
						Computed bool `json:"computed"`
					} `json:"attributes"`
					Blocks map[string]struct {
						Block struct {
							Attributes map[string]struct {
								Computed bool `json:"computed"`
							} `json:"attributes"`
						} `json:"block"`
					} `json:"block_types"`
				} `json:"block"`
			} `json:"resource_schemas"`
		} `json:"provider_schemas"`
	}
	if err := json.Unmarshal([]byte(schemaJSON), &schema); err != nil {
		return nil, err
	}
	types := schema.Schemas["example/unifi"].Resources

	trees := map[string]map[string]cty.Value{}
	add := func(address string, v object) {
		typ, name, _ := strings.Cut(strings.TrimPrefix(address, "data."), ".")
		if strings.HasPrefix(address, "data.") {
			typ = "data." + typ
		}
		if trees[typ] == nil {
			trees[typ] = map[string]cty.Value{}
		}
		trees[typ][name] = asCty(v)
	}
	// A resource deleted in UniFi would be unknown to a real plan; its old
	// values do here.
	for address, v := range w.State {
		add(address, v)
	}
	for address, v := range w.Live {
		add(address, v)
	}
	for address, v := range w.Data {
		add(address, v)
	}
	// A pending import can be referred to, as in a real plan.
	for _, i := range m.Imports {
		v, diags := i.Block.Body.Attributes["id"].Expr.Value(nil)
		if !diags.HasErrors() && w.State[i.To] == nil && w.Reads[v.AsString()] != nil {
			add(i.To, w.Reads[v.AsString()])
		}
	}
	roots, data := map[string]cty.Value{}, map[string]cty.Value{}
	for typ, names := range trees {
		if t, ok := strings.CutPrefix(typ, "data."); ok {
			data[t] = cty.ObjectVal(names)
		} else {
			roots[typ] = cty.ObjectVal(names)
		}
	}
	variables := map[string]cty.Value{}
	for name, v := range w.Variables {
		variables[name] = asCty(v.Value)
	}
	roots["data"], roots["var"] = cty.ObjectVal(data), cty.ObjectVal(variables)
	eval := &hcl.EvalContext{Variables: roots, Functions: map[string]function.Function{
		"plantimestamp": function.New(&function.Spec{
			Type: function.StaticReturnType(cty.String),
			Impl: func([]cty.Value, cty.Type) (cty.Value, error) { return cty.StringVal(w.Now), nil },
		}),
	}}
	evaluate := func(a *hclsyntax.Attribute) (any, error) {
		v, diags := a.Expr.Value(eval)
		if diags.HasErrors() {
			return nil, diags
		}
		data, err := ctyjson.Marshal(v, v.Type())
		var out any
		if err == nil {
			err = json.Unmarshal(data, &out)
		}
		return out, err
	}

	locals := map[string]cty.Value{}
	for _, f := range m.Files {
		for _, b := range f.Body.Blocks {
			if b.Type != "locals" {
				continue
			}
			for name, a := range b.Body.Attributes {
				v, diags := a.Expr.Value(eval)
				if diags.HasErrors() {
					return nil, diags
				}
				locals[name] = v
			}
		}
	}
	roots["local"] = cty.ObjectVal(locals)

	// Import blocks by target, and those whose resource no code declares.
	ids := map[string]string{}
	var changes, drift []object
	for _, i := range m.Imports {
		v, diags := i.Block.Body.Attributes["id"].Expr.Value(nil)
		if diags.HasErrors() {
			return nil, diags
		}
		id := v.AsString()
		ids[i.To] = id
		if m.Resources[i.To] != nil || w.State[i.To] != nil {
			continue
		}
		typ, name, _ := strings.Cut(i.To, ".")
		if !generates {
			return nil, fmt.Errorf("%s has no configuration", i.To)
		}
		if slices.Contains(w.Refuse, id) || w.Reads[id] == nil {
			return nil, fmt.Errorf("cannot import %s", id)
		}
		changes = append(changes, object{
			"address": i.To, "mode": "managed", "type": typ, "name": name,
			"change": object{
				"actions": []string{"no-op"}, "before": w.Reads[id], "after": w.Reads[id], "importing": object{"id": id},
			},
		})
	}

	addresses := slices.Collect(maps.Keys(m.Resources))
	for address := range w.State {
		if m.Resources[address] == nil {
			addresses = append(addresses, address)
		}
	}
	slices.Sort(addresses)
	for _, address := range addresses {
		typ, name, _ := strings.Cut(address, ".")
		state, inState := w.State[address]
		live, isLive := w.Live[address]
		id, importing := ids[address]
		importing = importing && !inState
		if importing && !isLive {
			live, isLive = w.Reads[id], w.Reads[id] != nil
		}
		row := func(before, after any) object {
			return object{
				"address": address, "mode": "managed", "type": typ, "name": name,
				"change": object{"actions": []string{"update"}, "before": before, "after": after},
			}
		}
		if inState {
			a, _ := json.Marshal(state)
			b, _ := json.Marshal(w.Live[address])
			if string(a) != string(b) {
				var after any
				if isLive {
					after = live
				}
				drift = append(drift, row(state, after))
			}
		}
		r := m.Resources[address]
		var before, after any
		if isLive && (inState || importing) {
			before = live
		}
		unknown := object{}
		if r != nil {
			desired := object{}
			for attr, s := range types[typ].Block.Attributes {
				var v any
				if a := r.Block.Body.Attributes[attr]; a != nil {
					if v, err = evaluate(a); err != nil {
						return nil, err
					}
				} else if s.Computed && before != nil {
					v = live[attr]
				} else if s.Computed {
					unknown[attr] = true // the provider sets it when it creates the object
					continue
				}
				desired[attr] = v
			}
			for block, s := range types[typ].Block.Blocks {
				elements := []any{}
				for _, b := range r.Block.Body.Blocks {
					if b.Type != block {
						continue
					}
					element := object{}
					for attr, sa := range s.Block.Attributes {
						if a := b.Body.Attributes[attr]; a != nil {
							if element[attr], err = evaluate(a); err != nil {
								return nil, err
							}
							continue
						}
						element[attr] = nil
						if sa.Computed {
							now, _ := live[block].([]any)
							was, _ := state[block].([]any)
							now = append(slices.Clone(was), now...)
							for _, e := range now {
								index, _ := evaluate(b.Body.Attributes["index"])
								if e, ok := e.(object); ok && e["index"] == index {
									element[attr] = e[attr]
								}
							}
						}
					}
					elements = append(elements, element)
				}
				desired[block] = elements
			}
			after = desired
		}
		if before == nil && after == nil {
			continue
		}
		change := row(before, after)
		detail := object{"actions": []string{"update"}, "before": before, "after": after}
		if importing {
			detail["importing"] = object{"id": id}
		} else {
			detail["after_unknown"] = unknown
			if asCty(before).RawEquals(asCty(after)) {
				detail["actions"] = []string{"no-op"}
			}
		}
		change["change"] = detail
		changes = append(changes, change)
	}

	var sources []object
	for address, v := range w.Data {
		sources = append(sources, object{"address": address, "mode": "data", "values": v})
	}
	given, declared := object{}, object{}
	for name, v := range w.Variables {
		given[name], declared[name] = object{"value": v.Value}, object{"sensitive": v.Sensitive}
	}
	configResources := make([]object, 0, len(m.Resources))
	for _, address := range slices.Sorted(maps.Keys(m.Resources)) {
		r := m.Resources[address]
		if r.Block == nil {
			continue
		}
		typ, name, _ := strings.Cut(address, ".")
		exprs := object{}
		for attr, a := range r.Block.Body.Attributes {
			src := strings.TrimSpace(string(a.Expr.Range().SliceBytes(r.File.Source)))
			switch {
			case len(a.Expr.Variables()) > 0:
				exprs[attr] = object{"references": []string{src}}
			case src == "null":
				exprs[attr] = object{}
			default:
				exprs[attr] = object{"constant_value": src}
			}
		}
		configResources = append(configResources, object{
			"address": address, "mode": "managed", "type": typ, "name": name, "expressions": exprs,
		})
	}
	return object{
		"format_version": "1.2", "resource_changes": changes, "resource_drift": drift,
		"prior_state":   object{"format_version": "1.0", "values": object{"root_module": object{"resources": sources}}},
		"variables":     given,
		"configuration": object{"root_module": object{"resources": configResources, "variables": declared}},
	}, nil
}

func asCty(v any) cty.Value {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	ty, err := ctyjson.ImpliedType(data)
	if err != nil {
		panic(err)
	}
	out, err := ctyjson.Unmarshal(data, ty)
	if err != nil {
		panic(err)
	}
	return out
}

var (
	errNotFound = errors.New("not found")
	errServer   = &controller.ServerError{Status: "500"}
)

// api answers every collection with its records, none unless set.
type api struct {
	records map[string][]object // by policy endpoint
	fail    map[string]error
	on      func(path string)
}

func (a *api) Do(ctx context.Context, _, path string, _, out any) error {
	if a.on != nil {
		a.on(path)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	endpoint := strings.TrimPrefix(path, "api/s/default/")
	endpoint = strings.Replace(endpoint, "/site/default/", "/site/{site}/", 1)
	if err := a.fail[endpoint]; err != nil {
		return err
	}
	records := a.records[endpoint]
	if records == nil {
		records = []object{}
	}
	var body any = object{"meta": object{"rc": "ok"}, "data": records}
	switch {
	case strings.HasSuffix(endpoint, "global/config/network"):
		body = object{"mdns": true}
	case strings.HasPrefix(endpoint, "v2/"):
		body = records
	}
	data, err := json.Marshal(body)
	raw, ok := out.(*json.RawMessage)
	if !ok {
		return fmt.Errorf("unexpected %T", out)
	}
	*raw = data
	return err
}

// site is one test's module, world and controller.
type site struct {
	t        *testing.T
	dir      string
	world    world
	api      *api
	worldTo  string
	warnings []string
}

func newSite(t *testing.T, files map[string]string) *site {
	t.Helper()
	s := &site{
		t: t, dir: t.TempDir(), worldTo: filepath.Join(t.TempDir(), "world.json"),
		api:   &api{records: map[string][]object{}, fail: map[string]error{}},
		world: world{State: map[string]object{}, Live: map[string]object{}, Data: map[string]object{}},
	}
	for name, text := range files {
		s.put(name, text)
	}
	return s
}

func (s *site) put(name, text string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, name), []byte(text), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

func (s *site) read(name string) string {
	s.t.Helper()
	data, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.t.Fatal(err)
	}
	return string(data)
}

// has adds a managed object that is applied: in state, and in UniFi as state
// has it. UniFi's collection gets a record for it.
func (s *site) has(address string, values object) {
	s.world.State[address], s.world.Live[address] = values, maps.Clone(values)
	typ, _, _ := strings.Cut(address, ".")
	p, _ := policy.For(typ)
	record := object{"_id": values["id"], "name": values["name"]}
	if mac, ok := values["mac"]; ok {
		record["mac"], record["adopted"] = mac, true
	}
	s.api.records[p.Endpoint] = append(s.api.records[p.Endpoint], record)
}

// ui changes a setting in UniFi.
func (s *site) ui(address, attribute string, v any) {
	next := maps.Clone(s.world.Live[address])
	next[attribute] = v
	s.world.Live[address] = next
}

// gone deletes a managed object in UniFi.
func (s *site) gone(address string) {
	typ, _, _ := strings.Cut(address, ".")
	p, _ := policy.For(typ)
	id := s.world.Live[address]["id"]
	delete(s.world.Live, address)
	s.api.records[p.Endpoint] = slices.DeleteFunc(s.api.records[p.Endpoint], func(r object) bool { return r["_id"] == id })
}

func (s *site) options() Options {
	s.t.Helper()
	data, err := json.Marshal(s.world)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(s.worldTo, data, 0o600); err != nil {
		s.t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		s.t.Fatal(err)
	}
	return Options{
		Config:     config.Config{Workdir: s.dir, Site: "default", APIKey: "canary-api-key"},
		Controller: s.api,
		NotFound:   func(err error) bool { return errors.Is(err, errNotFound) },
		TofuBinary: exe,
		// A race build of the fake would sleep a second at every exit.
		TofuEnv: append(os.Environ(), worldEnv+"="+s.worldTo, "GORACE=atexit_sleep_ms=0"),
		Warn:    func(err error) { s.warnings = append(s.warnings, err.Error()) },
	}
}

// snapshot is every file of the module directory but the lock.
func (s *site) snapshot() map[string]string {
	s.t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(s.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == "lock" {
			return err
		}
		data, err := os.ReadFile(path)
		name, _ := filepath.Rel(s.dir, path)
		out[name] = string(data)
		return err
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return out
}
