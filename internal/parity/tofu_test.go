// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package parity

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	provider = "registry.terraform.io/jamesbraid/unifi"
	fixtures = "../../tests/fixtures/reconcile/refresh"
)

// Run as tofu, this test binary replays the recording one directory above it.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "tofu" {
		// argv[0] is the symlink, by path or as PATH found it.
		link, err := exec.LookPath(os.Args[0])
		if err != nil {
			os.Exit(9)
		}
		root := filepath.Dir(filepath.Dir(link))
		if err := fakeTofu(root, os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "Error:", err)
			_ = os.WriteFile(filepath.Join(root, "unrecorded"), []byte(err.Error()+"\n"), 0o600)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

var importBlock = regexp.MustCompile(`to\s*=\s*(\S+)\s+id\s*=\s*"([^"]*)"`)

// fakeTofu answers the three commands a reconcile runs and nothing else.
func fakeTofu(root string, args []string) error {
	switch command := strings.Join(args, " "); {
	case command == "providers schema -json":
		return emit(filepath.Join(root, "schema.json"))
	case strings.HasPrefix(command, "show -json "):
		return emit(args[2])
	case args[0] != "plan" || strings.Contains(command, "-exclude"):
		return fmt.Errorf("no recording for: tofu %s", command)
	}
	data, err := os.ReadFile(filepath.Join(root, "plan.json"))
	if err != nil {
		return err
	}
	// An imports file asks for the plan that reads objects no code declares.
	if imports, err := os.ReadFile("ubitofu-imports.tf"); err == nil {
		if data, err = withImports(root, data, imports); err != nil {
			return err
		}
	}
	for _, a := range args {
		if out, ok := strings.CutPrefix(a, "-out="); ok {
			return os.WriteFile(out, data, 0o600)
		}
	}
	return fmt.Errorf("no recording for a plan without -out")
}

func emit(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(os.Stdout, f)
	return err
}

// withImports adds what the recording reads for each import block.
func withImports(root string, plan, imports []byte) ([]byte, error) {
	var reads map[string]read
	data, err := os.ReadFile(filepath.Join(root, "reads.json"))
	if err == nil {
		err = json.Unmarshal(data, &reads)
	}
	var doc values
	if err == nil {
		err = json.Unmarshal(plan, &doc)
	}
	if err != nil {
		return nil, err
	}
	var planned []any
	changes, _ := doc["resource_changes"].([]any)
	for _, block := range importBlock.FindAllStringSubmatch(string(imports), -1) {
		address, id := block[1], block[2]
		typ, name, _ := strings.Cut(address, ".")
		r, ok := reads[id]
		if !ok || r.Type != typ {
			return nil, fmt.Errorf("no recording for the import of %s as %s", id, typ)
		}
		changes = append(changes, change(address, "no-op", r.Values, r.Values, values{"importing": values{"id": id}}))
		planned = append(planned, values{
			"address": address, "mode": "managed", "type": typ, "name": name, "values": r.Values,
		})
	}
	doc["resource_changes"] = changes
	doc["planned_values"] = values{"root_module": values{"resources": planned}}
	return json.Marshal(doc)
}

func change(address, action string, before, after any, more values) values {
	typ, name, _ := strings.Cut(address, ".")
	body := values{
		"actions": []any{action}, "before": before, "after": after, "after_unknown": values{},
		"before_sensitive": values{}, "after_sensitive": values{},
	}
	maps.Copy(body, more)
	return values{
		"address": address, "mode": "managed", "type": typ, "name": name, "provider_name": provider, "change": body,
	}
}

type providerSchemas struct {
	Format    string `json:"format_version"`
	Providers map[string]struct {
		Resources map[string]any `json:"resource_schemas"`
	} `json:"provider_schemas"`
}

// replay is the plan, the schema and the collections of a recording.
func replay(t *testing.T, rec recording) (plan, schema []byte, collections map[string][]any) {
	t.Helper()
	var mine providerSchemas
	load(t, "testdata/schema.json", &mine)
	load(t, "testdata/collections.json", &collections)
	doc := values{"format_version": "1.2", "terraform_version": "1.12.0", "errored": false}
	objects := rec.Objects
	if !rec.NoSetting {
		objects = append(slices.Clone(objects), object{
			Address: "unifi_setting.this", State: values{"id": rec.Site, "site": rec.Site},
		})
	}
	var resources, changes, drift []any
	if rec.Fixture != "" {
		load(t, filepath.Join(fixtures, rec.Fixture+".plan.json"), &doc)
		theirs := providerSchemas{}
		data, err := os.ReadFile(filepath.Join(fixtures, "schema.json"))
		if err == nil {
			err = json.Unmarshal(data, &theirs)
		}
		if err != nil {
			t.Fatal(err)
		}
		maps.Copy(mine.Providers[provider].Resources, theirs.Providers[provider].Resources)
		var records []any
		load(t, filepath.Join(fixtures, rec.Fixture+".records.json"), &records)
		collections["rest/firewallgroup"] = records
		changes, _ = doc["resource_changes"].([]any)
		drift, _ = doc["resource_drift"].([]any)
		prior, _ := doc["prior_state"].(values)
		state, _ := prior["values"].(values)
		root, _ := state["root_module"].(values)
		resources, _ = root["resources"].([]any)
	}
	for _, o := range objects {
		typ, name, _ := strings.Cut(o.Address, ".")
		live, want := patch(o.State, o.UI), patch(o.State, o.Code)
		marks := sensitive(mine.Providers[provider].Resources[typ])
		add := func(list *[]any, action string, before, after any) {
			more := values{"before_sensitive": marks, "after_sensitive": marks}
			if before == nil && after != nil {
				more["after_unknown"] = values{"id": true}
			}
			*list = append(*list, change(o.Address, action, before, after, more))
		}
		if o.Gone {
			delete(want, "id")
			add(&drift, "delete", o.State, nil)
			add(&changes, "create", nil, want)
			continue
		}
		if !reflect.DeepEqual(o.State, live) {
			add(&drift, "update", o.State, live)
		}
		action := "no-op"
		if !reflect.DeepEqual(live, want) {
			action = "update"
		}
		add(&changes, action, live, want)
		resources = append(resources, values{
			"address": o.Address, "mode": "managed", "type": typ, "name": name, "provider_name": provider,
			"schema_version": 0, "values": live, "sensitive_values": marks,
		})
	}
	doc["resource_changes"], doc["resource_drift"] = changes, drift
	doc["prior_state"] = values{
		"format_version": "1.0", "terraform_version": "1.12.0",
		"values": values{"root_module": values{"resources": resources}},
	}
	maps.Copy(collections, rec.Records)
	plan, err := json.Marshal(doc)
	if err == nil {
		schema, err = json.Marshal(mine)
	}
	if err != nil {
		t.Fatal(err)
	}
	return plan, schema, collections
}

func patch(base, over values) values {
	out := maps.Clone(base)
	maps.Copy(out, over)
	return out
}

// sensitive is the mask tofu puts beside an object of this schema.
func sensitive(schema any) values {
	out := values{}
	resource, _ := schema.(values)
	block, _ := resource["block"].(values)
	attributes, _ := block["attributes"].(values)
	for name, a := range attributes {
		if attribute, _ := a.(values); attribute["sensitive"] == true {
			out[name] = true
		}
	}
	return out
}
