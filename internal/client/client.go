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
	"strings"

	"oddparts.dev/go-unifi/unifi"
	"oddparts.dev/ubitofu/internal/config"
	"oddparts.dev/ubitofu/internal/controller"
)

// New connects as cfg says, and says which of the client's errors is a 404.
func New(ctx context.Context, cfg config.Config) (controller.Doer, func(error) bool, error) {
	sdk := unifi.Config{BaseURL: cfg.ControllerURL, AllowInsecure: !cfg.VerifyTLS}
	if cfg.Dialect == "classic" {
		sdk.Username, sdk.Password = cfg.Username, string(cfg.Password)
	} else {
		sdk.APIKey = string(cfg.APIKey)
	}
	if cfg.CABundle != "" {
		var err error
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

// reader refuses every method but GET: ubitofu never changes UniFi.
type reader struct{ api controller.Doer }

func (r reader) Do(ctx context.Context, method, path string, body, out any) error {
	if method != http.MethodGet {
		return fmt.Errorf("refusing %s %s: ubitofu only reads from UniFi", method, path)
	}
	err := r.api.Do(ctx, method, path, body, out)
	var refused *unifi.APIError
	if errors.As(err, &refused) && refused.Status >= http.StatusInternalServerError {
		return &controller.ServerError{Status: fmt.Sprintf("%d %s", refused.Status, http.StatusText(refused.Status))}
	}
	return err
}
