// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package config

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	base    = "controller_url = \"https://unifi.example\"\nsite = \"default\"\n"
	apiKey  = "api_key_source = \"env\"\napi_key_ref = \"UNIFI_API_KEY\"\n"
	classic = "dialect = \"classic\"\nusername = \"admin\"\npassword_source = \"env\"\npassword_ref = \"UNIFI_PASSWORD\"\n"
	// Stands in for a secret wherever a test must not see it repeated.
	canary = "not-a-real-secret"
)

func lookup(name string) (string, bool) {
	v, ok := map[string]string{"UNIFI_API_KEY": canary, "UNIFI_PASSWORD": canary}[name]
	return v, ok
}

func load(t *testing.T, text string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ubitofu.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path, lookup)
}

func TestLoad(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	srv := httptest.NewTLSServer(nil)
	srv.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(bundle, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	def := Config{
		ControllerURL: "https://unifi.example", Site: "default", Workdir: cwd, Dialect: "unifi-os",
		APIKeySource: "env", APIKeyRef: "UNIFI_API_KEY", APIKey: canary, VerifyTLS: true, TofuBinary: "tofu",
	}
	with := func(edit func(*Config)) Config {
		c := def
		edit(&c)
		return c
	}
	tests := []struct {
		name, text string
		want       Config
	}{
		{"env api key", base + apiKey, def},
		{
			"comments and relative workdir", "# note\n" + base + apiKey + "workdir = \"./network\" # note\n",
			with(func(c *Config) { c.Workdir = filepath.Join(cwd, "network") }),
		},
		{"tls off", base + apiKey + "verify_tls = false\n", with(func(c *Config) { c.VerifyTLS = false })},
		{
			"ca bundle", base + apiKey + "verify_tls = true\nca_bundle = \"" + bundle + "\"\n",
			with(func(c *Config) { c.CABundle = bundle }),
		},
		{
			"op is not read at load", base + "api_key_source = \"op\"\napi_key_ref = \"op://vault/item/key\"\n",
			with(func(c *Config) { c.APIKeySource, c.APIKeyRef, c.APIKey = "op", "op://vault/item/key", "" }),
		},
		{"classic", base + classic, with(func(c *Config) {
			c.APIKeySource, c.APIKeyRef, c.APIKey = "", "", ""
			c.Dialect, c.Username, c.PasswordSource, c.PasswordRef, c.Password = "classic", "admin", "env", "UNIFI_PASSWORD", canary
		})},
		{"deletion limit", base + apiKey + "deletion_limit = 20\n", with(func(c *Config) { c.DeletionLimit = 20 })},
		{"tofu binary", base + apiKey + "tofu_binary = \"terraform\"\n", with(func(c *Config) { c.TofuBinary = "terraform" })},
		{"empty tofu binary defaults", base + apiKey + "tofu_binary = \"\"\n", def},
		{"crlf", strings.ReplaceAll(base+apiKey, "\n", "\r\n"), def},
		{"no final newline", strings.TrimSuffix(base+apiKey, "\n"), def},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := load(t, tt.text)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got  %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct{ name, text, want string }{
		{"typo", base + apiKey + "verify_ssl = false\n", `:5: unknown key "verify_ssl"; did you mean "verify_tls"?`},
		{"provider name", "api_url = \"x\"\n", `did you mean "controller_url"?`},
		{"first bad line wins", "sit = \"a\"\nzzz = 1\n", `:1: unknown key "sit"`},
		{"single quotes", "site = 'default'\n", ":1: strings take double quotes, not single quotes"},
		{"table", base + "[unifi]\nsite = \"x\"\n", ":3: tables ([section]) are not supported"},
		{"array of tables", "[[unifi]]\n", ":1: tables"},
		{"block", "unifi {\n}\n", ":1: tables"},
		{"bare word", "site = default\n", "site must be a double-quoted string"},
		{"number", "site = 1\n", "site must be a double-quoted string"},
		{"interpolation", "site = \"${x}\"\n", "site must be a double-quoted string"},
		{"quoted bool", "verify_tls = \"false\"\n", "verify_tls must be true or false"},
		{"deletion limit of none", "deletion_limit = 0\n", ":1: deletion_limit must be a whole number, 1 or more"},
		{"fractional deletion limit", "deletion_limit = 2.5\n", "deletion_limit must be a whole number"},
		{"quoted deletion limit", "deletion_limit = \"9\"\n", "deletion_limit must be a whole number"},
		{"duplicate", "site = \"a\"\nsite = \"b\"\n", ":2: Attribute redefined"},
		{"syntax", "site = \n", "ubitofu.toml:"},
		{"no url", "site = \"default\"\n", "controller_url is required"},
		{"userinfo", "controller_url = \"https://admin:" + canary + "@c\"\nsite = \"x\"\n", "must not contain a user name"},
		{"userinfo without a scheme", "controller_url = \"admin:" + canary + "@c\"\nsite = \"x\"\n", "must not contain a user name"},
		{"url with a path", "controller_url = \"https://c/unifi/\"\nsite = \"x\"\n", "with no path"},
		{"url without a scheme", "controller_url = \"c\"\nsite = \"x\"\n", "with no path"},
		{"url without tls", "controller_url = \"http://unifi.example\"\nsite = \"x\"\n", "must start with https://"},
		{"url that only looks local", "controller_url = \"http://127.0.0.1.example\"\nsite = \"x\"\n", "must start with https://"},
		{"another scheme", "controller_url = \"ftp://localhost\"\nsite = \"x\"\n", "must start with https://"},
		{"url with a query", "controller_url = \"https://c?key=" + canary + "\"\nsite = \"x\"\n", "no path or query"},
		{"url with a fragment", "controller_url = \"https://c#x\"\nsite = \"x\"\n", "no path or query"},
		{"url with only a port", "controller_url = \"https://:8443\"\nsite = \"x\"\n", "no path or query"},
		{"no site", "controller_url = \"https://c\"\n", "site is required"},
		{"dialect", base + "dialect = \"" + canary + "\"\n", `dialect must be "unifi-os" or "classic"`},
		{"no source", base, `api_key_source must be "env" or "op"`},
		{"no ref", base + "api_key_source = \"env\"\n", "api_key_ref is required"},
		{"unset variable", base + "api_key_source = \"env\"\napi_key_ref = \"MISSING\"\n", "environment variable MISSING is unset"},
		{"secret pasted as ref", base + "api_key_source = \"env\"\napi_key_ref = \"" + canary + "\"\n", "named by api_key_ref is unset"},
		{"secret pasted as source", base + "api_key_source = \"" + canary + "\"\n", "api_key_source must be"},
		{"secret unquoted", "api_key_ref = " + canary + "\n", "api_key_ref must be"},
		{"secret in single quotes", "api_key_ref = '" + canary + "'\n", "single quotes"},
		{"secret under unknown key", "api_key = \"" + canary + "\"\n", `unknown key "api_key"`},
		{"classic without user", base + "dialect = \"classic\"\n", "username is required"},
		{"classic without source", base + "dialect = \"classic\"\nusername = \"a\"\n", "password_source must be"},
		{"ca without verify", base + apiKey + "verify_tls = false\nca_bundle = \"/nonexistent\"\n", "cannot be used when verify_tls is false"},
		{"ca missing", base + apiKey + "ca_bundle = \"/nonexistent\"\n", "existing regular file"},
		{"ca not a certificate", base + apiKey + "ca_bundle = \"config.go\"\n", "must hold a PEM certificate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := load(t, tt.text)
			if err == nil {
				t.Fatal("no error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q lacks %q", err, tt.want)
			}
			if strings.Contains(err.Error(), canary) {
				t.Errorf("error repeats a value: %q", err)
			}
		})
	}
}

func TestSecretDoesNotPrint(t *testing.T) {
	cfg, err := load(t, base+apiKey)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{fmt.Sprintf("%v %+v %#v %s %q %x", cfg, cfg, cfg, cfg.APIKey, cfg.APIKey, cfg.APIKey), string(encoded)} {
		if strings.Contains(out, canary) || strings.Contains(out, fmt.Sprintf("%x", canary)) {
			t.Errorf("secret printed: %s", out)
		}
	}
}

// Config files of earlier releases must keep working.
func TestOpVaultIsIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ubitofu.toml")
	text := "controller_url = \"https://c\"\nsite = \"x\"\napi_key_source = \"op\"\n" +
		"api_key_ref = \"op://ExampleVault/item/field\"\nop_vault = \"ExampleVault\"\nworkdir = \".\"\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path, os.LookupEnv)
	if err != nil || c.APIKeyRef != "op://ExampleVault/item/field" {
		t.Fatalf("%q, %v", c.APIKeyRef, err)
	}
}

func TestPlainHTTPIsOnlyForThisMachine(t *testing.T) {
	for _, url := range []string{"http://localhost:8080", "http://127.0.0.1:1/", "http://[::1]:8080", "https://192.0.2.1:8443"} {
		if err := CheckURL(url); err != nil {
			t.Errorf("%s: %v", url, err)
		}
	}
}
