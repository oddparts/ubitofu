// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package compat says what this ubitofu is tested with. compat.json is where the
// live tests take their controller images from, and a release needs those tests.
package compat

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"oddparts.dev/ubitofu/internal/controller"
)

//go:embed compat.json
var raw []byte

type list struct {
	Schema      int               `json:"schema"`
	Controllers map[string]string `json:"controllers"` // image by live test line
	Provider    string            `json:"provider"`
	GoUnifi     string            `json:"go_unifi"`
}

func read() (l list, err error) {
	err = json.Unmarshal(raw, &l)
	return l, err
}

// networks is the UniFi Network versions tested, oldest first.
func (l list) networks() []string {
	var out []string
	for _, line := range slices.Sorted(maps.Keys(l.Controllers)) {
		_, tag, _ := strings.Cut(l.Controllers[line], ":")
		version, _, _ := strings.Cut(tag, "-") // the image tag leads with it
		out = append(out, version)
	}
	return out
}

// Controller returns the UniFi Network version the controller runs, with an
// error if ubitofu is not tested with it or it cannot be read.
func Controller(ctx context.Context, api controller.Doer, site string) (string, error) {
	l, err := read()
	if err != nil {
		return "", err
	}
	var body json.RawMessage
	var answer struct {
		Data []struct {
			Version string `json:"version"`
		} `json:"data"`
	}
	if err = api.Do(ctx, http.MethodGet, "api/s/"+url.PathEscape(site)+"/stat/sysinfo", nil, &body); err == nil {
		err = json.Unmarshal(body, &answer)
	}
	if err != nil || len(answer.Data) == 0 || answer.Data[0].Version == "" {
		return "", errors.Join(errors.New("cannot read the controller's version"), err)
	}
	version, tested := answer.Data[0].Version, l.networks()
	if !slices.Contains(tested, version) {
		return version, fmt.Errorf("UniFi Network %s is not a version ubitofu is tested with (%s); read the plan with care",
			version, strings.Join(tested, ", "))
	}
	return version, nil
}
