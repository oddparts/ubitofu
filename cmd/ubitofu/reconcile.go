// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"oddparts.dev/ubitofu/internal/compat"
	"oddparts.dev/ubitofu/internal/config"
	"oddparts.dev/ubitofu/internal/controller"
	"oddparts.dev/ubitofu/internal/report"
	reconciler "oddparts.dev/ubitofu/internal/run"
)

// connector makes the controller client, and says which of its errors is a 404.
type connector func(context.Context, *config.Config) (controller.Doer, func(error) bool, error)

// shell runs the commands.
type shell struct{ connect connector }

func (s shell) Reconcile(ctx context.Context, cfg config.Config, opts options) (outcome, error) {
	return s.run(ctx, cfg, opts, "reconcile", reconciler.Reconcile)
}

func (s shell) Generate(ctx context.Context, cfg config.Config, opts options) (outcome, error) {
	return s.run(ctx, cfg, opts, report.Generate, reconciler.Generate)
}

func (s shell) run(ctx context.Context, cfg config.Config, opts options, command string,
	do func(context.Context, reconciler.Options) report.Report,
) (result outcome, err error) {
	// Opened first, so a bad path fails before anything is written.
	out := os.Stdout
	if opts.output != "-" {
		if out, err = os.OpenFile(opts.output, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644); err != nil {
			return outcome{}, err
		}
		defer func() { err = errors.Join(err, out.Close()) }()
	}
	say := func(err error) { fmt.Fprintln(os.Stderr, "ubitofu:", err) }
	rep := report.Report{Command: command, DryRun: opts.dryRun}
	api, notFound, err := s.connect(ctx, &cfg)
	if err != nil {
		rep.Err = err
	} else {
		version, untested := compat.Controller(ctx, api, cfg.Site)
		if version != "" {
			fmt.Fprintln(os.Stderr, "ubitofu: the controller runs UniFi Network", version)
		}
		if untested != nil {
			say(errors.New("warning: " + cfg.Redact(untested.Error())))
		}
		rep = do(ctx, reconciler.Options{
			Config: cfg, Controller: api, NotFound: notFound,
			DryRun: opts.dryRun, AllowDelete: opts.allowDelete, HoldDelete: opts.holdDelete,
			Released:  opts.releasedDelete,
			SavedPlan: opts.plan,
			Warn:      say,
		})
	}
	return outcomeOf(rep), errors.Join(rep.Err, write(out, rep, opts.format))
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
