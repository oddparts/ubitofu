// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package config reads ubitofu.toml: flat `key = value` lines, parsed as HCL
// attributes. No error repeats a value from the file, which may be a secret.
package config

import (
	"cmp"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/gocty"
)

// Config is the loaded and validated configuration.
type Config struct {
	ControllerURL  string
	Site           string
	Workdir        string // absolute
	Dialect        string // "unifi-os" or "classic"
	APIKeySource   string // "env" or "op"
	APIKeyRef      string
	Username       string
	PasswordSource string // "env" or "op"
	PasswordRef    string
	VerifyTLS      bool
	CABundle       string
	DeletionLimit  int    // 0 leaves the default
	TofuBinary     string // "tofu" when empty

	// Set only when the matching source is "env"; an "op" ref is read at use.
	APIKey   Secret
	Password Secret
}

// Secret is a credential that formats and marshals as "(sensitive)".
type Secret string

const redacted = "(sensitive)"

// Format implements fmt.Formatter, so no verb prints the value.
func (Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// MarshalText implements encoding.TextMarshaler.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

var (
	tableLine = regexp.MustCompile(`(?m)^[ \t]*\[`)
	envName   = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
)

// Load reads and validates the file at path. lookupEnv is os.LookupEnv outside tests.
func Load(path string, lookupEnv func(string) (string, bool)) (Config, error) {
	cfg := Config{Workdir: ".", Dialect: "unifi-os", VerifyTLS: true, TofuBinary: "tofu"}
	src, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	if err := cfg.parse(path, src); err != nil {
		return Config{}, err
	}
	if err := cfg.validate(lookupEnv); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if cfg.Workdir, err = filepath.Abs(cfg.Workdir); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c *Config) keys() map[string]any {
	return map[string]any{
		"controller_url":  &c.ControllerURL,
		"site":            &c.Site,
		"workdir":         &c.Workdir,
		"dialect":         &c.Dialect,
		"api_key_source":  &c.APIKeySource,
		"api_key_ref":     &c.APIKeyRef,
		"username":        &c.Username,
		"password_source": &c.PasswordSource,
		"password_ref":    &c.PasswordRef,
		"verify_tls":      &c.VerifyTLS,
		"ca_bundle":       &c.CABundle,
		"deletion_limit":  &c.DeletionLimit,
		"tofu_binary":     &c.TofuBinary,
	}
}

func (c *Config) parse(path string, src []byte) error {
	const noTables = "tables ([section]) are not supported; write every key at the top level"
	file, diags := hclsyntax.ParseConfig(src, path, hcl.InitialPos)
	if diags.HasErrors() {
		if loc := tableLine.FindIndex(src); loc != nil {
			return fmt.Errorf("%s:%d: %s", path, 1+strings.Count(string(src[:loc[0]]), "\n"), noTables)
		}
		d := diags[0]
		if d.Subject == nil {
			return fmt.Errorf("%s: %s", path, d.Summary)
		}
		msg := d.Summary
		if at := d.Subject.Start.Byte; at < len(src) && src[at] == '\'' {
			msg = "strings take double quotes, not single quotes"
		}
		return fmt.Errorf("%s:%d: %s", path, d.Subject.Start.Line, msg)
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return fmt.Errorf("%s: not a list of key = value lines", path)
	}
	if len(body.Blocks) > 0 {
		return fmt.Errorf("%s:%d: %s", path, body.Blocks[0].TypeRange.Start.Line, noTables)
	}

	keys := c.keys()
	attrs := slices.SortedFunc(maps.Values(body.Attributes), func(a, b *hclsyntax.Attribute) int {
		return cmp.Compare(a.SrcRange.Start.Byte, b.SrcRange.Start.Byte)
	})
	for _, attr := range attrs {
		if attr.Name == "op_vault" {
			continue // earlier releases required it beside an "op" source; nothing reads it now
		}
		at := fmt.Sprintf("%s:%d", path, attr.SrcRange.Start.Line)
		dst, known := keys[attr.Name]
		if !known {
			return fmt.Errorf("%s: %w", at, unknownKey(attr.Name, keys))
		}
		v, diags := attr.Expr.Value(nil)
		valid := !diags.HasErrors() && !v.IsNull()
		switch dst := dst.(type) {
		case *string:
			if !valid || v.Type() != cty.String {
				return fmt.Errorf("%s: %s must be a double-quoted string", at, attr.Name)
			}
			*dst = v.AsString()
		case *bool:
			if !valid || v.Type() != cty.Bool {
				return fmt.Errorf("%s: %s must be true or false", at, attr.Name)
			}
			*dst = v.True()
		case *int:
			limit := 0
			if valid && v.Type() == cty.Number {
				_ = gocty.FromCtyValue(v, &limit) // stays 0 unless it is a whole number
			}
			if limit < 1 {
				return fmt.Errorf("%s: %s must be a whole number, 1 or more", at, attr.Name)
			}
			*dst = limit
		}
	}
	return nil
}

func unknownKey(name string, keys map[string]any) error {
	switch name {
	case "api_url": // the provider's name for it, too far off for edit distance
		return errors.New(`unknown key "api_url"; did you mean "controller_url"?`)
	}
	closest := slices.MinFunc(slices.Sorted(maps.Keys(keys)), func(a, b string) int {
		return cmp.Compare(distance(name, a), distance(name, b))
	})
	return fmt.Errorf("unknown key %q; did you mean %q?", name, closest)
}

// distance is the Levenshtein edit distance.
func distance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range len(a) {
		diag := row[0]
		row[0] = i + 1
		for j := range len(b) {
			cost := 1
			if a[i] == b[j] {
				cost = 0
			}
			diag, row[j+1] = row[j+1], min(row[j]+1, row[j+1]+1, diag+cost)
		}
	}
	return row[len(b)]
}

func (c *Config) validate(lookupEnv func(string) (string, bool)) error {
	if c.ControllerURL == "" {
		return errors.New("controller_url is required")
	}
	if err := CheckURL(c.ControllerURL); err != nil {
		return err
	}
	if c.Site == "" {
		return errors.New("site is required")
	}
	if c.TofuBinary == "" {
		c.TofuBinary = "tofu"
	}
	if c.CABundle != "" {
		if !c.VerifyTLS {
			return errors.New("ca_bundle cannot be used when verify_tls is false")
		}
		if info, err := os.Stat(c.CABundle); err != nil || !info.Mode().IsRegular() {
			return errors.New("ca_bundle must name an existing regular file")
		}
		if pem, err := os.ReadFile(c.CABundle); err != nil || !x509.NewCertPool().AppendCertsFromPEM(pem) {
			return errors.New("ca_bundle must hold a PEM certificate")
		}
	}
	switch c.Dialect {
	case "unifi-os":
		return credential("api_key", c.APIKeySource, c.APIKeyRef, &c.APIKey, lookupEnv)
	case "classic":
		if c.Username == "" {
			return errors.New(`username is required by dialect "classic"`)
		}
		return credential("password", c.PasswordSource, c.PasswordRef, &c.Password, lookupEnv)
	}
	return errors.New(`dialect must be "unifi-os" or "classic"`)
}

// CheckURL refuses a controller_url that ubitofu cannot use. Its error does not
// repeat the URL.
func CheckURL(raw string) error {
	// Any "@": a password holding "/" or a URL without a scheme parses as no user.
	if strings.Contains(raw, "@") {
		return errors.New("controller_url must not contain a user name or password")
	}
	// go-unifi drops a path, and the wrong place answering 404 reads as "not served".
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || strings.Trim(u.Path, "/") != "" || strings.ContainsAny(raw, "?#") {
		return errors.New("controller_url must be like https://HOST or https://HOST:PORT, with no path or query")
	}
	// The API key or password would cross the network readable; a tunnel ends on this machine.
	if u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname())) {
		return errors.New("controller_url must start with https://; http:// is only for this machine, such as http://localhost:8080")
	}
	return nil
}

func loopback(host string) bool {
	ip, err := netip.ParseAddr(host)
	return host == "localhost" || err == nil && ip.IsLoopback()
}

// IsEnvName reports whether ref can be printed as an environment variable's
// name; anything else may be a pasted secret.
func IsEnvName(ref string) bool { return envName.MatchString(ref) }

// Redact cuts the credentials from text someone else worded.
func (c Config) Redact(text string) string {
	for _, secret := range []Secret{c.APIKey, c.Password} {
		if secret != "" {
			text = strings.ReplaceAll(text, string(secret), "[redacted]")
		}
	}
	return text
}

// ErrUnset is a credential variable that the environment lacks.
var ErrUnset = errors.New("is unset or empty")

func credential(name, source, ref string, dst *Secret, lookupEnv func(string) (string, bool)) error {
	if source != "env" && source != "op" {
		return fmt.Errorf(`%s_source must be "env" or "op"`, name)
	}
	if ref == "" {
		return fmt.Errorf("%s_ref is required", name)
	}
	if source == "op" {
		return nil
	}
	value, _ := lookupEnv(ref)
	if value == "" {
		// A ref that does not look like a variable name may be a pasted secret.
		variable := "the environment variable named by " + name + "_ref"
		if envName.MatchString(ref) {
			variable = "environment variable " + ref
		}
		return fmt.Errorf("%s %w", variable, ErrUnset)
	}
	*dst = Secret(value)
	return nil
}
