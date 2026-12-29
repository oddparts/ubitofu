// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"golang.org/x/mod/semver"

	"oddparts.dev/ubitofu/internal/config"
	"oddparts.dev/ubitofu/internal/controller"
	"oddparts.dev/ubitofu/internal/coverage"
	"oddparts.dev/ubitofu/internal/module"
)

// failure is what a check found wrong, with one thing to do about it.
type failure struct{ problem, fix string }

type checkup struct {
	out    io.Writer
	cfg    config.Config
	failed int
}

// say prints one check's result. detail is shown when it passed.
func (c *checkup) say(name, detail string, f *failure) {
	if f == nil {
		_, _ = fmt.Fprintf(c.out, "ok    %s: %s\n", name, detail)
		return
	}
	c.failed++
	_, _ = fmt.Fprintf(c.out, "FAIL  %s: %s\n      fix: %s\n", name, c.cfg.Redact(f.problem), f.fix)
}

func (c *checkup) skip(why string, names ...string) {
	for _, name := range names {
		_, _ = fmt.Fprintf(c.out, "skip  %s: %s\n", name, why)
	}
}

// doctor checks what a run needs. It only reads from UniFi.
func doctor(ctx context.Context, path string, connect connector, out io.Writer) int {
	c := &checkup{out: out}
	cfg, err := config.Load(path, os.LookupEnv)
	if err != nil {
		c.say("config", "", configFailure(path, err))
		detail, f := checkTofu(ctx)
		c.say("tofu", detail, f)
		c.skip("needs a working config", "working directory", "provider version", "provider settings",
			"controller", "login", "read access")
		return exitUsage
	}
	c.cfg = cfg
	c.say("config", path, nil)
	detail, f := checkTofu(ctx)
	c.say("tofu", detail, f)
	detail, f = checkWorkdir(cfg.Workdir)
	c.say("working directory", detail, f)
	if info, err := os.Stat(cfg.Workdir); err != nil || !info.IsDir() {
		c.skip("no working directory", "provider version", "provider settings")
	} else {
		detail, f = checkProviderVersion(cfg.Workdir)
		c.say("provider version", detail, f)
		detail, f = checkProviderSettings(cfg)
		c.say("provider settings", detail, f)
	}
	c.controller(ctx, path, connect)
	if c.failed > 0 {
		_, _ = fmt.Fprintf(c.out, "\n%d check(s) failed.\n", c.failed)
		return exitError
	}
	_, _ = fmt.Fprintln(c.out, "\nEvery check passed.")
	return exitOK
}

func configFailure(path string, err error) *failure {
	fix := "correct " + path + " as the message says"
	switch {
	case errors.Is(err, fs.ErrNotExist):
		fix = "run ubitofu init --url https://HOST in an empty directory, or name your file with --config"
	case errors.Is(err, config.ErrUnset):
		fix = "export that variable with the controller credential in it"
	}
	return &failure{err.Error(), fix}
}

func checkTofu(ctx context.Context) (string, *failure) {
	install := "install OpenTofu " + minTofu + " or later and put tofu on PATH"
	out, err := exec.CommandContext(ctx, "tofu", "version", "-json").Output()
	if err != nil {
		return "", &failure{"tofu version: " + err.Error(), install}
	}
	var doc struct {
		Version string `json:"terraform_version"`
	}
	if json.Unmarshal(out, &doc) != nil || !semver.IsValid("v"+doc.Version) {
		return "", &failure{"tofu version -json did not give a version", install}
	}
	if semver.Compare("v"+doc.Version, "v"+minTofu) < 0 {
		return "", &failure{"OpenTofu " + doc.Version + " is older than ubitofu is tested with", install}
	}
	return "OpenTofu " + doc.Version, nil
}

func checkWorkdir(dir string) (string, *failure) {
	fix := "give this user write access to " + dir + ", or point workdir at the module's directory"
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return "", &failure{dir + " is not a directory", "create it, or point workdir at the module's directory"}
	}
	f, err := os.CreateTemp(dir, ".ubitofu-doctor-*")
	if err != nil {
		return "", &failure{err.Error(), fix}
	}
	if err := errors.Join(f.Close(), os.Remove(f.Name())); err != nil {
		return "", &failure{err.Error(), fix}
	}
	return dir + " is writable", nil
}

// parse reads one HCL file's top level. A file that is missing or does not parse
// gives nil and the reason.
func parse(path string) (*hclsyntax.Body, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	file, diags := hclsyntax.ParseConfig(src, path, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, diags
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return nil, errors.New(path + " is not HCL")
	}
	return body, nil
}

// checkProviderVersion reads what tofu init chose, from the lock file.
func checkProviderVersion(dir string) (string, *failure) {
	init := "run tofu init -upgrade in " + dir
	want := fmt.Sprintf("set source = %q and version = %q in required_providers, then %s",
		providerSource, coverage.ProviderVersion, init)
	body, err := parse(filepath.Join(dir, ".terraform.lock.hcl"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", &failure{"the module has no .terraform.lock.hcl", "run tofu init in " + dir}
	} else if err != nil {
		return "", &failure{err.Error(), init}
	}
	var other []string
	for _, b := range body.Blocks {
		if b.Type != "provider" || len(b.Labels) != 1 || !strings.HasSuffix(b.Labels[0], "/unifi") {
			continue
		}
		if b.Labels[0] != providerSource {
			other = append(other, b.Labels[0])
			continue
		}
		var version string
		if a := b.Body.Attributes["version"]; a != nil {
			if v, diags := a.Expr.Value(nil); !diags.HasErrors() && v.Type() == cty.String && !v.IsNull() {
				version = v.AsString()
			}
		}
		if !semver.IsValid("v"+version) || semver.Compare("v"+version, "v"+coverage.ProviderVersion) < 0 {
			return "", &failure{fmt.Sprintf("the module has oddparts/unifi %q; ubitofu is tested with %s",
				version, coverage.ProviderVersion), want}
		}
		// A lock file arrives with a clone; the provider does not.
		data := cmp.Or(os.Getenv("TF_DATA_DIR"), ".terraform")
		if !filepath.IsAbs(data) {
			data = filepath.Join(dir, data)
		}
		if _, err := os.Stat(filepath.Join(data, "providers", providerSource, version)); err != nil {
			return "", &failure{"oddparts/unifi " + version + " is locked but not installed", "run tofu init in " + dir}
		}
		return "oddparts/unifi " + version, nil
	}
	if len(other) > 0 {
		return "", &failure{"the module uses " + strings.Join(other, ", "), want}
	}
	return "", &failure{"the module does not use oddparts/unifi", want}
}

// checkProviderSettings looks for what tofu plan needs and ubitofu.toml does not
// give the provider.
func checkProviderSettings(cfg config.Config) (string, *failure) {
	paths, err := filepath.Glob(filepath.Join(cfg.Workdir, "*.tf"))
	if err != nil {
		return "", &failure{err.Error(), "rename the working directory"}
	}
	more, _ := filepath.Glob(filepath.Join(cfg.Workdir, "*.tofu"))
	set := map[string]bool{}
	for _, path := range append(paths, more...) {
		body, err := parse(path)
		if err != nil {
			return "", &failure{err.Error(), "correct that file; tofu validate shows more"}
		}
		for _, b := range body.Blocks {
			if b.Type == "provider" && slices.Equal(b.Labels, []string{"unifi"}) && b.Body.Attributes["alias"] == nil {
				for name := range b.Body.Attributes {
					set[name] = true
				}
			}
		}
	}
	has := func(attribute, variable string) bool { return set[attribute] || os.Getenv(variable) != "" }
	switch {
	case set["cloud_connector"]:
	case !has("api_url", "UNIFI_API"):
		return "", &failure{
			"the provider has no controller URL",
			`set api_url in the provider "unifi" block, or export UNIFI_API`,
		}
	case !has("api_key", "UNIFI_API_KEY") && (!has("username", "UNIFI_USERNAME") || !has("password", "UNIFI_PASSWORD")):
		fix := "export UNIFI_API_KEY for tofu"
		if cfg.Dialect == "classic" {
			fix = "export UNIFI_USERNAME and UNIFI_PASSWORD for tofu"
		}
		return "", &failure{"the provider has no credential", fix}
	case !cfg.VerifyTLS && !set["allow_insecure"] && os.Getenv("UNIFI_INSECURE") != "true":
		return "", &failure{
			"verify_tls is false for ubitofu, but the provider will verify the certificate",
			`set allow_insecure = true in the provider "unifi" block`,
		}
	}
	return "a URL and a credential for tofu", nil
}

// reach asks for the controller's front page, without any credential.
func reach(ctx context.Context, cfg config.Config) error {
	transport := &http.Transport{
		Proxy:           http.ProxyFromEnvironment,
		TLSClientConfig: &tls.Config{InsecureSkipVerify: !cfg.VerifyTLS}, //nolint:gosec // as configured
	}
	defer transport.CloseIdleConnections()
	if cfg.CABundle != "" {
		pem, err := os.ReadFile(cfg.CABundle)
		if err != nil {
			return err
		}
		transport.TLSClientConfig.RootCAs = x509.NewCertPool()
		transport.TLSClientConfig.RootCAs.AppendCertsFromPEM(pem)
	}
	client := http.Client{
		Transport:     transport,
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.ControllerURL, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	return response.Body.Close()
}

const serverLog = "look for that request in the server.log of UniFi Network"

// fixFor is fix, unless the controller itself broke.
func fixFor(err error, fix string) string {
	var failed *controller.ServerError
	if errors.As(err, &failed) {
		return serverLog
	}
	return fix
}

// controller checks reachability, then login, then reading, each needing the last.
func (c *checkup) controller(ctx context.Context, path string, connect connector) {
	if err := reach(ctx, c.cfg); err != nil {
		var certificate *tls.CertificateVerificationError
		f := &failure{err.Error(), "check controller_url in " + path + " and that this machine can reach it"}
		if errors.As(err, &certificate) {
			f.fix = "set ca_bundle in " + path + " to the certificate that signed the controller's, " +
				"or verify_tls = false if you trust the network"
		}
		c.say("controller", "", f)
		c.skip("the controller was not reached", "login", "read access")
		return
	}
	c.say("controller", c.cfg.ControllerURL, nil)

	credential := "check api_key_ref in " + path + " and that the key has not been revoked"
	if c.cfg.Dialect == "classic" {
		credential = "check username and password_ref in " + path + "; the account must be a local one without 2FA"
	}
	api, notFound, err := connect(ctx, &c.cfg)
	var sites []string
	if err == nil {
		sites, err = listSites(ctx, api)
	}
	if err != nil {
		c.say("login", "", &failure{err.Error(), fixFor(err, credential)})
		c.skip("not logged in", "read access")
		return
	}
	if !slices.Contains(sites, c.cfg.Site) {
		c.say("login", "", &failure{
			fmt.Sprintf("this login has no site %q; it sees %s", c.cfg.Site, strings.Join(sites, ", ")),
			"set site in " + path + " to one of those, or give the account access to it",
		})
		c.skip("no such site", "read access")
		return
	}
	c.say("login", "site "+c.cfg.Site, nil)

	// What the module manages must be served. A broken module is reported above.
	var managed []string
	if m, err := module.Load(c.cfg.Workdir); err == nil {
		for address := range m.Resources {
			typ, _, _ := strings.Cut(address, ".")
			managed = append(managed, typ)
		}
	}
	client := controller.Client{
		API: api, Site: c.cfg.Site, NotFound: notFound, Extra: coverage.Endpoints(),
	}
	inv, err := client.Read(ctx, managed)
	if err != nil {
		c.say("read access", "", &failure{err.Error(), fixFor(err, "give this account at least view access to UniFi Network")})
		return
	}
	if len(inv.Unread) > 0 {
		var failed []string
		for _, typ := range slices.Sorted(maps.Keys(inv.Unread)) {
			failed = append(failed, typ+" ("+inv.Unread[typ]+")")
		}
		c.say("read access", "", &failure{
			"UniFi failed to list " + strings.Join(failed, ", ") + "; a run captures everything else",
			serverLog,
		})
		return
	}
	unread := 0
	for _, collection := range inv.Extra {
		if collection.Err != nil {
			unread++
		}
	}
	detail := fmt.Sprintf("%d objects listed", len(inv.Records))
	if unread > 0 {
		detail += fmt.Sprintf("; %d coverage-only collections refused, which runs report as not checked", unread)
	}
	c.say("read access", detail, nil)
}

// listSites is also the first request an API key is tried on.
func listSites(ctx context.Context, api controller.Doer) ([]string, error) {
	var body struct {
		Meta struct {
			RC string `json:"rc"`
		} `json:"meta"`
		Data []struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := api.Do(ctx, http.MethodGet, "api/self/sites", nil, &body); err != nil {
		return nil, fmt.Errorf("GET api/self/sites: %w", err)
	}
	if body.Meta.RC != "ok" {
		return nil, errors.New("GET api/self/sites: the answer is not a successful list")
	}
	var names []string
	for _, site := range body.Data {
		names = append(names, site.Name)
	}
	return names, nil
}
