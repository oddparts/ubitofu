// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package tofu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/value"
)

const (
	missing = "Missing Configuration for Required Attribute"
	invalid = "Invalid Attribute Combination"
)

// fakeErrors is what the fake's import plan says about an object, by name: a
// summary and, for a missing attribute, its path.
var fakeErrors = map[string][][2]string{
	"top":      {{missing, "password"}},
	"nested":   {{missing, "l2tp.pre_shared_key"}},
	"block":    {{missing, "auth_server[0].secret"}},
	"both":     {{missing, "l2tp.pre_shared_key"}, {invalid, ""}},
	"notsaved": {{missing, "name"}},
	"nowhere":  {{"Error Listing AP Groups", ""}},
	"onekey":   {{invalid, oneKey}},
	"nokey":    {{invalid, oneKey}},
	"onename":  {{invalid, "At least one attribute out of [wireguard.private_key,wireguard.interface] must be specified"}},
	"twokeys":  {{invalid, "These attributes cannot be configured together: [wireguard.private_key,wireguard.private_key_wo]"}},
}

// oneKey is how the provider framework spells the paths of such a rule.
const oneKey = "At least one attribute out of [wireguard.private_key.<.private_key,wireguard.private_key.<.private_key_wo,wireguard.private_key] must be specified"

var importTo = regexp.MustCompile(`to\s*=\s*(\S+)`)

// fakeImports plans the import file as tofu does: it fails on a configuration
// error, yet writes a plan holding everything it read.
func fakeImports(args []string) int {
	switch args[0] {
	case "plan":
		config, _ := os.ReadFile(importFile) // none in a plain plan
		var addresses []string
		code := 0
		for _, m := range importTo.FindAllStringSubmatch(string(config), -1) {
			addresses = append(addresses, m[1])
			typ, name, _ := strings.Cut(m[1], ".")
			for _, e := range fakeErrors[name] {
				code = 1
				address := typ + "." + name
				if name == "nowhere" {
					address = ""
				}
				detail := e[1]
				if e[0] == missing {
					detail = "Must set a configuration value for the " + e[1] + " attribute as the provider has marked it as required."
				}
				line, _ := json.Marshal(map[string]any{"diagnostic": map[string]string{
					"severity": "error", "summary": e[0], "address": address, "detail": detail,
				}})
				fmt.Println(string(line))
			}
		}
		file := strings.TrimPrefix(args[len(args)-1], "-out=")
		if os.WriteFile(file, []byte(strings.Join(addresses, "\n")), 0o600) != nil {
			return 2
		}
		return code
	case "show":
		data, err := os.ReadFile(args[len(args)-1])
		if err != nil {
			return 2
		}
		var changes []any
		for _, address := range strings.Fields(string(data)) {
			typ, name, _ := strings.Cut(address, ".")
			object := map[string]any{"name": name}
			switch typ {
			case "unifi_radius_user":
				object["password"] = "live-secret"
			case "unifi_vpn_server":
				object["l2tp"] = map[string]any{"pre_shared_key": "live-secret"}
			case "unifi_radius_profile":
				object["auth_server"] = []any{map[string]any{"secret": "live-secret"}}
			case "unifi_vpn_client":
				wireguard := map[string]any{"interface": "wan"}
				if name != "nokey" {
					wireguard["private_key"] = "live-secret"
				}
				object["wireguard"] = wireguard
			}
			changes = append(changes, map[string]any{
				"address": address, "mode": "managed", "type": typ, "name": name,
				"change": map[string]any{"actions": []string{"no-op"}, "before": object, "after": object},
			})
		}
		out, _ := json.Marshal(map[string]any{"format_version": "1.2", "resource_changes": changes, "errored": true})
		_, _ = os.Stdout.Write(out)
	}
	return 0
}

// A secret the provider insists on is null in the config tofu generates for an
// import, which fails the plan although the object was read.
func TestReadImportsRequiredSecret(t *testing.T) {
	name := &tfjson.SchemaAttribute{AttributeType: cty.String, Required: true}
	secret := &tfjson.SchemaAttribute{AttributeType: cty.String, Required: true, Sensitive: true}
	schema := Schema{
		"unifi_radius_user": {Attributes: map[string]*tfjson.SchemaAttribute{"name": name, "password": secret}},
		"unifi_vpn_server": {Attributes: map[string]*tfjson.SchemaAttribute{"name": name, "l2tp": {
			Optional: true,
			AttributeNestedType: &tfjson.SchemaNestedAttributeType{
				NestingMode: tfjson.SchemaNestingModeSingle,
				Attributes:  map[string]*tfjson.SchemaAttribute{"pre_shared_key": secret},
			},
		}}},
		"unifi_vpn_client": {Attributes: map[string]*tfjson.SchemaAttribute{"name": name, "wireguard": {
			Required: true,
			AttributeNestedType: &tfjson.SchemaNestedAttributeType{
				NestingMode: tfjson.SchemaNestingModeSingle,
				Attributes: map[string]*tfjson.SchemaAttribute{
					"interface":      {AttributeType: cty.String, Optional: true},
					"private_key":    {AttributeType: cty.String, Optional: true, Sensitive: true},
					"private_key_wo": {AttributeType: cty.String, Optional: true, Sensitive: true, WriteOnly: true},
				},
			},
		}}},
		"unifi_radius_profile": {
			Attributes: map[string]*tfjson.SchemaAttribute{"name": name},
			NestedBlocks: map[string]*tfjson.SchemaBlockType{"auth_server": {
				NestingMode: tfjson.SchemaNestingModeList,
				Block:       &tfjson.SchemaBlock{Attributes: map[string]*tfjson.SchemaAttribute{"secret": secret}},
			}},
		},
	}
	adopted := map[string]func(value.Value) value.Value{
		"unifi_radius_user.top": func(v value.Value) value.Value { return v.Members()["password"] },
		"unifi_vpn_server.nested": func(v value.Value) value.Value {
			return v.Members()["l2tp"].Members()["pre_shared_key"]
		},
		"unifi_vpn_client.onekey": func(v value.Value) value.Value {
			return v.Members()["wireguard"].Members()["private_key"]
		},
		"unifi_radius_profile.block": func(v value.Value) value.Value {
			return v.Members()["auth_server"].Elements()[0].Members()["secret"]
		},
	}
	refused := map[string]string{
		"unifi_vpn_client.nokey":     invalid,
		"unifi_vpn_client.onename":   invalid,
		"unifi_vpn_client.twokeys":   invalid,
		"unifi_vpn_server.both":      invalid,
		"unifi_radius_user.notsaved": missing,
		"unifi_radius_user.nowhere":  "Error Listing AP Groups",
	}
	var imports []Import
	for address := range adopted {
		imports = append(imports, Import{Address: address, ID: "1"})
	}
	for address := range refused {
		imports = append(imports, Import{Address: address, ID: "2"})
	}

	r, _ := fakeRunner(t, "imports")
	reads, err := r.ReadImports(context.Background(), schema, imports)
	if err != nil {
		t.Fatal(err)
	}
	for address, secretOf := range adopted {
		if read := reads[address]; read.Refused != "" {
			t.Errorf("%s refused: %s", address, read.Refused)
		} else if got := secretOf(read.Values).Kind(); got != value.KindSecret {
			t.Errorf("%s: secret read as %v", address, got)
		}
	}
	for address, summary := range refused {
		if got, want := reads[address].Refused, "tofu plan: exit status 1; "+summary; got != want {
			t.Errorf("%s refused with %q, want %q", address, got, want)
		}
	}
}

func TestWriteImportFileFallbackAndExisting(t *testing.T) {
	payload := []byte(importMarker + "import {}\n")

	for _, linkErr := range []error{syscall.EPERM, syscall.ENOTSUP} {
		t.Run(linkErr.Error(), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, importFile)
			err := writeImportFile(dir, path, payload, func(string, string) error {
				return &os.LinkError{Op: "link", Err: linkErr}
			})
			if err != nil {
				t.Fatalf("fallback failed: %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != string(payload) {
				t.Fatalf("got %q, %v", got, err)
			}
			// Must refuse to overwrite an existing file on fallback too.
			err = writeImportFile(dir, path, []byte("overwrite"), func(string, string) error {
				return &os.LinkError{Op: "link", Err: linkErr}
			})
			if !errors.Is(err, fs.ErrExist) {
				t.Fatalf("expected ErrExist, got %v", err)
			}
			if after, _ := os.ReadFile(path); string(after) != string(payload) {
				t.Errorf("existing file overwritten: %q", after)
			}
		})
	}

	t.Run("refuses existing via link", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, importFile)
		if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeImportFile(dir, path, payload, os.Link); !errors.Is(err, fs.ErrExist) {
			t.Fatalf("expected ErrExist, got %v", err)
		}
		if got, _ := os.ReadFile(path); string(got) != "keep" {
			t.Errorf("existing file changed: %q", got)
		}
	})
}
