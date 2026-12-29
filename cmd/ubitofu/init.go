// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"

	"oddparts.dev/ubitofu/internal/config"
	"oddparts.dev/ubitofu/internal/coverage"
)

const providerSource = "registry.terraform.io/oddparts/unifi"

// Older releases are not tested.
const minTofu = "1.12.0"

var errNotEmpty = errors.New("is not empty; init only writes into an empty directory")

// scaffoldOptions is what init is told about the controller. It takes references
// to credentials, never credentials.
type scaffoldOptions struct {
	dir, url, site, username, apiKeyRef, passwordRef string
	insecure                                         bool
}

func (o *scaffoldOptions) register(flags *flag.FlagSet) {
	flags.StringVar(&o.dir, "dir", ".", "init: the empty `directory` to write into")
	flags.StringVar(&o.url, "url", "", "init: the controller's `URL`, https://HOST (required)")
	flags.StringVar(&o.site, "site", "default", "init: the site's `name`")
	flags.StringVar(&o.username, "username", "", "init: log in as this `user`, for a controller without API keys")
	flags.StringVar(&o.apiKeyRef, "api-key-ref", "", "init: variable `name` or op:// reference of the API key (default UNIFI_API_KEY)")
	flags.StringVar(&o.passwordRef, "password-ref", "", "init: the same for --username's password (default UNIFI_PASSWORD)")
	flags.BoolVar(&o.insecure, "insecure", false, "init: do not verify the controller's TLS certificate")
}

// check refuses a bad value without repeating it, as it may hold a secret.
func (o *scaffoldOptions) check() error {
	switch {
	case o.url == "":
		return errors.New("--url is required")
	case o.site == "":
		return errors.New("--site must not be empty")
	case o.username == "" && o.passwordRef != "":
		return errors.New("--password-ref needs --username")
	case o.username != "" && o.apiKeyRef != "":
		return errors.New("--api-key-ref and --username are two ways to log in; give one")
	}
	if err := config.CheckURL(o.url); err != nil {
		return err
	}
	for flag, ref := range map[string]string{"--api-key-ref": o.apiKeyRef, "--password-ref": o.passwordRef} {
		if ref != "" && !config.IsEnvName(ref) && !strings.HasPrefix(ref, "op://") {
			return fmt.Errorf("%s takes an environment variable's name or an op:// reference, never the secret itself", flag)
		}
	}
	return nil
}

// files renders the module. quote keeps a value from being read as a template.
func (o *scaffoldOptions) files() map[string]string {
	quote := func(s string) string { return string(hclwrite.TokensForValue(cty.StringVal(s)).Bytes()) }

	name, ref, variable := "api_key", o.apiKeyRef, "UNIFI_API_KEY"
	settings := ""
	if o.username != "" {
		name, ref, variable = "password", o.passwordRef, "UNIFI_PASSWORD"
		settings = "dialect         = \"classic\"\nusername        = " + quote(o.username) + "\n"
	}
	if ref == "" {
		ref = variable
	}
	source := "env"
	if strings.HasPrefix(ref, "op://") {
		source = "op"
	}
	toml := "controller_url  = " + quote(o.url) + "\nsite            = " + quote(o.site) + "\n" + settings +
		fmt.Sprintf("%-15s = %q\n%-15s = %s\n", name+"_source", source, name+"_ref", quote(ref))

	// The provider cannot read ubitofu.toml, so it needs the credential too.
	need := variable
	if o.username != "" {
		need = "UNIFI_USERNAME and " + variable
	}
	how := "# The provider reads " + need + " from the environment.\n"
	if source == "op" {
		how += "# With 1Password:\n#   " + variable + "=" + strconv.Quote(ref) + " op run -- tofu plan\n"
	} else if ref != variable {
		how += "# ubitofu.toml reads " + ref + ", so set both to the same value.\n"
	}
	attrs := [][2]string{{"api_url", quote(o.url)}, {"site", quote(o.site)}}
	if o.insecure {
		toml += "verify_tls      = false\n"
		attrs = append(attrs, [2]string{"allow_insecure", "true"})
	}
	width := 0
	for _, a := range attrs {
		width = max(width, len(a[0]))
	}
	var provider strings.Builder
	for _, a := range attrs {
		fmt.Fprintf(&provider, "  %-*s = %s\n", width, a[0], a[1])
	}
	return map[string]string{
		"ubitofu.toml": toml,
		"providers.tf": fmt.Sprintf(`terraform {
  required_version = ">= %s"
  required_providers {
    unifi = {
      source  = %q
      version = %q
    }
  }
}

%sprovider "unifi" {
%s}
`, minTofu, providerSource, coverage.ProviderVersion, how, provider.String()),
		// State and plans hold secrets.
		".gitignore": ".terraform/\n.ubitofu/\n*.tfstate\n*.tfstate.*\n*.tfplan\n",
	}
}

func (o *scaffoldOptions) write(out io.Writer) error {
	if err := os.MkdirAll(o.dir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(o.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// A new repository is as good as empty.
		if entry.Name() != ".git" {
			return fmt.Errorf("%s %w", o.dir, errNotEmpty)
		}
	}
	files := o.files()
	for _, name := range []string{".gitignore", "providers.tf", "ubitofu.toml"} {
		if err := create(filepath.Join(o.dir, name), files[name]); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(out, "wrote", filepath.Join(o.dir, name))
	}
	_, _ = fmt.Fprintf(out, "\nNext, in %s with the credential in the environment:\n"+
		"  tofu init\n  ubitofu doctor\n  ubitofu generate\n", o.dir)
	return nil
}

// create writes a new file and fails if anything is there.
func create(path, text string) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fs.FileMode(0o644))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	_, err = f.WriteString(text)
	return err
}
