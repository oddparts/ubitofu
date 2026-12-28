// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"oddparts.dev/ubitofu/internal/config"
	"oddparts.dev/ubitofu/internal/controller"
	"oddparts.dev/ubitofu/internal/report"
	reconciler "oddparts.dev/ubitofu/internal/run"
)

// connector makes the controller client, and says which of its errors is a 404.
type connector func(config.Config) (controller.Doer, func(error) bool, error)

func noClient(config.Config) (controller.Doer, func(error) bool, error) {
	return nil, nil, errors.New("this build has no UniFi client yet")
}

// shell runs the commands.
type shell struct{ connect connector }

func (s shell) Reconcile(ctx context.Context, cfg config.Config, opts options) (result outcome, err error) {
	// Opened first, so a bad path fails before anything is written.
	out := os.Stdout
	if opts.output != "-" {
		if out, err = os.OpenFile(opts.output, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644); err != nil {
			return outcome{}, err
		}
		defer func() { err = errors.Join(err, out.Close()) }()
	}
	rep := report.Report{DryRun: opts.dryRun}
	api, notFound, err := s.connect(cfg)
	if err != nil {
		rep.Err = err
	} else {
		rep = reconciler.Reconcile(ctx, reconciler.Options{
			Config: cfg, Controller: api, NotFound: notFound,
			DryRun: opts.dryRun, AllowDelete: opts.allowDelete,
			Warn: func(err error) { fmt.Fprintln(os.Stderr, "ubitofu:", err) },
		})
	}
	return outcomeOf(rep), errors.Join(rep.Err, write(out, rep, opts.format))
}

func (shell) Generate(context.Context, config.Config, options) (outcome, error) {
	return outcome{}, errUnimplemented
}

func outcomeOf(rep report.Report) outcome {
	return outcome{pending: rep.Exit(true) == exitPending, attention: rep.Exit(false) == exitAttention}
}

func write(out *os.File, rep report.Report, format string) error {
	text := rep.Human()
	if format == "json" {
		var err error
		if text, err = rep.JSON(); err != nil {
			return err
		}
	}
	_, err := out.Write(text)
	return err
}
