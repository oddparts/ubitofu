// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package tofu

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"oddparts.dev/ubitofu/internal/value"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func recordedSchema(t *testing.T) Schema {
	t.Helper()
	schema, err := decodeSchema(readFile(t, "testdata/schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

func field(v value.Value, name string) string {
	if v.Kind() != value.KindObject {
		return v.String()
	}
	return v.Members()[name].String()
}

// The recordings are OpenTofu 1.12 plans taken after one firewall group,
// applied as "lab-hosts", was left alone, renamed, deleted or recreated.
func TestRecordedRefreshes(t *testing.T) {
	for shape, want := range map[string]struct{ base, desired, live string }{
		"insync":   {`"lab-hosts"`, `"lab-hosts"`, `"lab-hosts"`},
		"ui_edit":  {`"lab-hosts"`, `"lab-hosts"`, `"lab-servers"`},
		"conflict": {`"lab-hosts"`, `"lab-clients"`, `"lab-servers"`},
		"deleted":  {`"lab-hosts"`, `"lab-hosts"`, `null`},
		"rekeyed":  {`"lab-hosts"`, `"lab-hosts"`, `null`},
	} {
		t.Run(shape, func(t *testing.T) {
			plan, secrets, err := decodePlan(readFile(t, "testdata/"+shape+".plan.json"), recordedSchema(t))
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Changes) != 1 || len(secrets) != 0 {
				t.Fatalf("changes %v, secrets %d", plan.Changes, len(secrets))
			}
			c := plan.Changes[0]
			got := []string{c.Address, field(c.Base, "name"), field(c.Desired, "name"), field(c.Live, "name")}
			expect := []string{"unifi_firewall_group.lab", want.base, want.desired, want.live}
			if !reflect.DeepEqual(got, expect) || c.Importing {
				t.Errorf("got %v importing=%v, want %v", got, c.Importing, expect)
			}
		})
	}
}

// Live is read from a change's "before"; in every recording that is the
// object in prior_state, and where prior_state lacks it, Live is Null.
func TestLiveIsPriorState(t *testing.T) {
	for _, shape := range []string{"insync", "ui_edit", "conflict", "deleted", "rekeyed", "rehomed_noop"} {
		data := readFile(t, "testdata/"+shape+".plan.json")
		var doc struct {
			Prior struct {
				Values struct {
					Root struct {
						Resources []struct{ Values map[string]any }
					} `json:"root_module"`
				}
			} `json:"prior_state"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		plan, _, err := decodePlan(data, recordedSchema(t))
		if err != nil {
			t.Fatal(err)
		}
		live := plan.Changes[0].Live
		if rows := doc.Prior.Values.Root.Resources; len(rows) == 0 {
			if live.Kind() != value.KindNull {
				t.Errorf("%s: live = %v, want null", shape, live)
			}
		} else if want := (&decoder{}).side(rows[0].Values, nil, nil); !value.Equal(live, want) {
			t.Errorf("%s: live = %v, prior_state = %v", shape, live, want)
		}
	}
}

func TestNewIDAndEmptyPlan(t *testing.T) {
	plan, _, err := decodePlan(readFile(t, "testdata/rehomed_noop.plan.json"), Schema{"unifi_firewall_zone": recordedSchema(t)["unifi_firewall_group"]})
	if err != nil {
		t.Fatal(err)
	}
	if c := plan.Changes[0]; value.Equal(c.Base.Members()["id"], c.Live.Members()["id"]) {
		t.Errorf("base and live ids are the same: %v", c.Base)
	}
	plan, _, err = decodePlan(readFile(t, "testdata/empty.plan.json"), Schema{})
	if err != nil || len(plan.Changes) != 0 {
		t.Errorf("empty plan: %v, %v", plan.Changes, err)
	}
}

const secretSchema = `{"format_version":"1.0","provider_schemas":{"example/provider":{"resource_schemas":{
"ex_thing":{"version":0,"block":{
 "attributes":{
  "name":{"type":"string","optional":true},
  "id":{"type":"string","computed":true},
  "big":{"type":"number","optional":true},
  "password":{"type":"string","optional":true,"sensitive":true},
  "password_wo":{"type":"string","optional":true,"write_only":true},
  "plain":{"type":["object",{"a":"string","b":"string"}],"optional":true},
  "tags":{"type":["map","string"],"optional":true},
  "server":{"optional":true,"nested_type":{"nesting_mode":"map","attributes":{
   "host":{"type":"string","optional":true},
   "key":{"type":"string","optional":true,"sensitive":true}}}}
 },
 "block_types":{"peer":{"nesting_mode":"list","block":{"attributes":{
   "ip":{"type":"string","optional":true},
   "psk":{"type":"string","optional":true,"sensitive":true}}}}}
}}}}}}`

// The secrets are marked in turn by the schema, this run and the previous run.
// Live has them withheld: null, empty or left out.
const secretPlan = `{"format_version":"1.2",
"resource_drift":[{"address":"ex_thing.a","mode":"managed","type":"ex_thing","change":{"actions":["update"],
 "before":{"name":"old-secret-name","big":12345678901234567890.000000000000000001,"password":"hunter2-old",
  "password_wo":null,"plain":{"a":"aaaa-secret","b":null},"tags":{"t":"tag-secret"},
  "server":{"one":{"host":"h","key":"server-key-secret"}},"peer":[{"ip":"i","psk":"psk-secret"}]},
 "after":{"name":"live-name","big":1,"password":null,"plain":{"a":"aaaa-secret"},"tags":{},
  "server":{"one":{"host":"h","key":""}},"peer":[{"ip":"i"}]},
 "before_sensitive":{"name":true,"plain":true},"after_sensitive":{}}}],
"resource_changes":[{"address":"ex_thing.a","mode":"managed","type":"ex_thing","change":{"actions":["update"],
 "before":{"name":"live-name","big":1,"password":null,"plain":{"a":"aaaa-secret"},"tags":{},
  "server":{"one":{"host":"h","key":""}},"peer":[{"ip":"i"}]},
 "after":{"name":"code-name","big":1,"password":"hunter2-new","plain":{"a":"aaaa-secret","b":null},
  "tags":{"t":"tag-secret"},"server":{"one":{"host":"h"}},"peer":[{"ip":"i","psk":"psk-secret"}]},
 "after_unknown":{"id":true,"peer":[{}]},
 "before_sensitive":{},"after_sensitive":{"tags":{"t":true}}}},
 {"address":"ex_thing.new","mode":"managed","type":"ex_thing","change":{"actions":["no-op"],"importing":{"id":"x"},
  "before":{"name":"n"},"after":{"name":"n"},"after_unknown":{}}},
 {"address":"ex_thing.gone","mode":"managed","type":"ex_thing","change":{"actions":["delete"],
  "before":{"name":"g"},"after":null}},
 {"address":"ex_thing.gone","mode":"managed","type":"ex_thing","deposed":"0001","change":{"actions":["delete"],
  "before":{"name":"deposed"},"after":null}},
 {"address":"data.ex_thing.d","mode":"data","type":"ex_thing","change":{"actions":["read"],"after":{}}}],
"variables":{"token":{"value":"from-tfvars-secret"}},
"configuration":{"root_module":{"variables":{"token":{"sensitive":true}}}}}`

func secretSchemaDecoded(t *testing.T) Schema {
	t.Helper()
	schema, err := decodeSchema([]byte(secretSchema))
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestSecrets(t *testing.T) {
	plan, secrets, err := decodePlan([]byte(secretPlan), secretSchemaDecoded(t))
	if err != nil {
		t.Fatal(err)
	}
	var addresses []string
	for _, c := range plan.Changes {
		addresses = append(addresses, fmt.Sprintf("%s %v", c.Address, c.Importing))
	}
	if want := []string{"ex_thing.a false", "ex_thing.gone false", "ex_thing.new true"}; !reflect.DeepEqual(addresses, want) {
		t.Fatalf("changes = %v, want %v", addresses, want)
	}
	printed := fmt.Sprintf("%v %+v", plan, plan)
	for _, secret := range []string{"hunter2", "aaaa-secret", "tag-secret", "server-key", "psk-secret", "old-secret-name", "live-name", "code-name"} {
		if strings.Contains(printed, secret) {
			t.Errorf("%q was printed", secret)
		}
		if !strings.Contains(strings.Join(secrets, " "), secret) {
			t.Errorf("%q is not listed for cutting from errors", secret)
		}
	}
	if !strings.Contains(strings.Join(secrets, " "), "from-tfvars-secret") {
		t.Error("the sensitive variable is not listed")
	}

	a := plan.Changes[0]
	base, desired, live := a.Base.Members(), a.Desired.Members(), a.Live.Members()
	if got := base["big"].String(); got != "12345678901234567890.000000000000000001" {
		t.Errorf("big = %s", got)
	}
	if desired["id"].Kind() != value.KindUnknown {
		t.Errorf("unknown id = %v", desired["id"])
	}
	for what, v := range map[string]value.Value{
		"null password":          live["password"],
		"write-only":             base["password_wo"],
		"left out write-only":    live["password_wo"],
		"null in masked object":  base["plain"].Members()["b"],
		"left out block secret":  live["peer"].Elements()[0].Members()["psk"],
		"empty nested secret":    live["server"].Members()["one"].Members()["key"],
		"left out nested secret": desired["server"].Members()["one"].Members()["key"],
		"left out map secret":    live["tags"].Members()["t"],
	} {
		if v.Kind() != value.KindUnknown {
			t.Errorf("%s = %v, want unknown", what, v)
		}
	}
	// Only the name, which really changed, differs.
	for _, diff := range [][2]value.Value{{a.Base, a.Live}, {a.Desired, a.Live}} {
		paths := value.Diff(diff[0], diff[1])
		var names []string
		for _, p := range paths {
			names = append(names, fmt.Sprint(p[0]))
		}
		if len(paths) == 0 || strings.Contains(strings.Join(names, " "), "password") ||
			strings.Contains(strings.Join(names, " "), "server") || strings.Contains(strings.Join(names, " "), "peer") ||
			strings.Contains(strings.Join(names, " "), "plain") {
			t.Errorf("differences = %v", names)
		}
	}
	gone := plan.Changes[1]
	if gone.Desired.Kind() != value.KindNull || gone.Live.Kind() != value.KindObject {
		t.Errorf("orphan: desired %v, live %v", gone.Desired, gone.Live)
	}
}

func TestDecodeRefusals(t *testing.T) {
	change := `{"address":"ex_thing.a","mode":"managed","type":"ex_thing","change":{"before":{"password":"s3cr3t-value"}}}`
	for name, tc := range map[string]struct{ data, want string }{
		"not a plan":   {`{"format_version":"1.0","resource_changes":[12345678]}`, "unreadable plan JSON"},
		"new major":    {`{"format_version":"2.0"}`, "unreadable plan JSON"},
		"twice":        {`{"format_version":"1.0","resource_changes":[` + change + `,` + change + `]}`, "unreadable plan JSON"},
		"unknown type": {`{"format_version":"1.0","resource_changes":[` + strings.ReplaceAll(change, "ex_thing", "ex_other") + `]}`, `no resource type "ex_other"`},
	} {
		_, _, err := decodePlan([]byte(tc.data), secretSchemaDecoded(t))
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := decodeSchema([]byte(`{}`)); err == nil {
		t.Error("a schema with no format version was accepted")
	}
}

func TestWhatCodeCanRead(t *testing.T) {
	plan, secrets, err := decodePlan([]byte(`{"format_version":"1.2",
"prior_state":{"format_version":"1.0","values":{"root_module":{"resources":[
 {"address":"data.ex_thing.d","mode":"data","type":"ex_thing","values":{"id":"d1","big":12345678901234567890,"password":"data-secret"},
  "sensitive_values":{"password":true}},
 {"address":"ex_thing.a","mode":"managed","type":"ex_thing","values":{"name":"n"}}]}}},
"resource_changes":[{"address":"ex_thing.a","mode":"managed","type":"ex_thing","change":{"actions":["no-op"],"before":{"name":"n"},"after":{"name":"n"}}}],
"variables":{"site":{"value":"lab"},"token":{"value":"var-secret"}},
"configuration":{"root_module":{"variables":{"site":{},"token":{"sensitive":true}}}}}`), secretSchemaDecoded(t))
	if err != nil {
		t.Fatal(err)
	}
	if plan.Changes[0].Type != "ex_thing" {
		t.Errorf("type = %q", plan.Changes[0].Type)
	}
	got := fmt.Sprintf("%v %v", plan.Data, plan.Variables)
	want := `map[data.ex_thing.d:{"big":12345678901234567890,"id":"d1","password":"(sensitive)"}] map[site:"lab" token:(sensitive)]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if len(secrets) != 2 {
		t.Errorf("secrets to cut from errors: %d", len(secrets))
	}
	if len(plan.Config) == 0 {
		t.Error("expected canonical configuration JSON")
	}
}

func TestPlanConfigCanonical(t *testing.T) {
	a, _, err := decodePlan([]byte(`{"format_version":"1.2","configuration":{"root_module":{"variables":{"b":{"sensitive":true},"a":{}}}}}`), Schema{})
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := decodePlan([]byte(`{"format_version":"1.2","configuration":{"root_module":{"variables":{"a":{},"b":{"sensitive":true}}}}}`), Schema{})
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Config) == 0 || !bytes.Equal(a.Config, b.Config) {
		t.Errorf("config not canonical: %s vs %s", a.Config, b.Config)
	}
	empty, _, err := decodePlan([]byte(`{"format_version":"1.2"}`), Schema{})
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Config) != 0 {
		t.Errorf("expected empty config, got %s", empty.Config)
	}
}
