// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package client connects to a UniFi controller through go-unifi, to read it.
package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"oddparts.dev/go-unifi/unifi"
	"oddparts.dev/ubitofu/internal/config"
	"oddparts.dev/ubitofu/internal/controller"
)

// New connects as cfg says, and says which of the client's errors is a 404. It
// stores a credential read from 1Password in cfg, so that the run redacts it.
func New(ctx context.Context, cfg *config.Config) (controller.Doer, func(error) bool, error) {
	sdk := unifi.Config{BaseURL: cfg.ControllerURL, AllowInsecure: !cfg.VerifyTLS}
	var err error
	if cfg.Dialect == "classic" {
		if cfg.PasswordSource == "op" {
			cfg.Password, err = opRead(ctx, cfg.PasswordRef)
		}
		sdk.Username, sdk.Password = cfg.Username, string(cfg.Password)
	} else {
		if cfg.APIKeySource == "op" {
			cfg.APIKey, err = opRead(ctx, cfg.APIKeyRef)
		}
		sdk.APIKey = string(cfg.APIKey)
	}
	if err != nil {
		return nil, nil, err
	}
	if cfg.CABundle != "" {
		if sdk.CABundle, err = os.ReadFile(cfg.CABundle); err != nil {
			return nil, nil, err
		}
	}
	api, err := unifi.New(ctx, &sdk)
	if err != nil {
		// A refused login carries the controller's own message.
		if sdk.Password != "" {
			err = errors.New(strings.ReplaceAll(err.Error(), sdk.Password, "[redacted]"))
		}
		return nil, nil, err
	}
	return reader{api}, notFound, nil
}

func notFound(err error) bool {
	var nf *unifi.NotFoundError
	return errors.As(err, &nf)
}

// serverError finds the status in the SDK's wording of a 5xx answer, which has no
// type of its own: once retries ran out, and for a 501, which it does not retry.
var serverError = regexp.MustCompile(` (5\d\d[A-Za-z ]*), giving up after \d+ attempt\(s\)$|\((5\d\d[A-Za-z ]*)\) for GET `)

// reader refuses every method but GET: ubitofu never changes UniFi.
type reader struct{ api controller.Doer }

func (r reader) Do(ctx context.Context, method, path string, body, out any) error {
	if method != http.MethodGet {
		return fmt.Errorf("refusing %s %s: ubitofu only reads from UniFi", method, path)
	}
	err := r.api.Do(ctx, method, path, body, out)
	if err != nil {
		if m := serverError.FindStringSubmatch(err.Error()); m != nil {
			return &controller.ServerError{Status: m[1] + m[2]}
		}
	}
	return err
}

// opRead reads ref with the 1Password CLI. Its errors repeat neither the
// reference, which may be a pasted secret, nor anything op printed.
func opRead(ctx context.Context, ref string) (config.Secret, error) {
	cmd := exec.CommandContext(ctx, "op", "read", ref)
	cmd.Stdin = os.Stdin
	cmd.WaitDelay = time.Second // for a child of op that outlives it
	out, err := cmd.Output()
	value := strings.TrimSpace(string(out))
	switch {
	case ctx.Err() != nil:
		return "", fmt.Errorf("op read: %w", ctx.Err())
	case err != nil:
		return "", fmt.Errorf("1Password is unavailable (op read: %w); sign in or use an \"env\" source", err)
	case value == "":
		return "", errors.New("op read returned nothing")
	}
	return config.Secret(value), nil
}
