// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Command ubitofu-capture is the capture-to-merge recipe: it runs ubitofu in a
// git checkout and proposes what it wrote. .github/workflows/capture.yml calls it.
package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"oddparts.dev/ubitofu/internal/client"
	"oddparts.dev/ubitofu/internal/config"
)

type options struct {
	config      string
	base        string
	prefix      string // of every branch the recipe owns
	automerge   bool
	mergeMethod string
	allowDelete []string
	holdDelete  []string
	// Deletions released on a proposal that is still open.
	releasedDelete []string
	// Statuses the proposal's commit needs before it is merged.
	requireStatus []string
	outcome       string
	plan          string
	minUptime     time.Duration
	notify        string
	ubitofu       string
	eventName     string
	repository    string
	apiURL        string
	token         string
	runURL        string
	environment   string   // KEY=value lines
	private       []string // the names set from environment
	connect       func(context.Context, config.Config) (controllerInfo, error)
	stdout        io.Writer
	retryAfter    time.Duration
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Getenv, options{connect: readController(client.New), stdout: os.Stdout, retryAfter: 2 * time.Second})
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ubitofu-capture:", err)
		os.Exit(1)
	}
}

const usage = "usage: ubitofu-capture capture|gate|applied [flags]"

func run(ctx context.Context, args []string, getenv func(string) string, o options) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	mode := args[0]
	var allow string
	flags := flag.NewFlagSet("ubitofu-capture", flag.ContinueOnError)
	flags.StringVar(&o.config, "config", "ubitofu.toml", "ubitofu's config `file`")
	flags.StringVar(&o.base, "base", "main", "the `branch` captures are proposed to")
	flags.StringVar(&o.prefix, "branch-prefix", "ubitofu", "`prefix` of the branches this recipe owns")
	flags.BoolVar(&o.automerge, "automerge", false, "merge captures that need nobody")
	flags.StringVar(&o.mergeMethod, "merge-method", "squash", "`how` to merge them: squash, rebase or merge")
	flags.StringVar(&allow, "allow-delete", "", "`addresses` to release from the deletion limit, separated by spaces or commas")
	flags.Func("require-status", "merge a capture only once its commit has a successful status of this `name`; repeatable", func(name string) error {
		if name == "" {
			return errors.New("empty name")
		}
		o.requireStatus = append(o.requireStatus, name)
		return nil
	})
	flags.StringVar(&o.plan, "plan", "", "gate: the saved plan `file` about to be applied, which must still fit UniFi")
	flags.StringVar(&o.outcome, "outcome", "", "applied: the apply's `result`, success or failure")
	flags.StringVar(&o.notify, "notify", "", "shell `command` to run when a person is needed")
	flags.DurationVar(&o.minUptime, "min-uptime", time.Hour, "a controller up for less than this has just restarted")
	flags.StringVar(&o.ubitofu, "ubitofu", "ubitofu", "the ubitofu `binary`")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	o.allowDelete = strings.FieldsFunc(allow, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' })
	o.eventName, o.repository, o.apiURL = getenv("GITHUB_EVENT_NAME"), getenv("GITHUB_REPOSITORY"), getenv("GITHUB_API_URL")
	o.token, o.environment = getenv("UBITOFU_TOKEN"), getenv("UBITOFU_ENV")
	if server, id := getenv("GITHUB_SERVER_URL"), getenv("GITHUB_RUN_ID"); server != "" && id != "" {
		o.runURL = server + "/" + o.repository + "/actions/runs/" + id
	}
	// A pull request's code, perhaps from a fork, must never run beside credentials.
	if strings.HasPrefix(o.eventName, "pull_request") {
		return fmt.Errorf("refusing to run for a %s event: run on a schedule, by hand or after a push", o.eventName)
	}
	// Anywhere else a mask would show the secret it is meant to hide.
	masks := io.Discard
	if getenv("GITHUB_ACTIONS") == "true" {
		masks = o.stdout
	}
	private, err := setEnvironment(o.environment, masks)
	o.private = private
	// The token is for this program alone, not for tofu's providers or the hook.
	if err := errors.Join(os.Unsetenv("UBITOFU_TOKEN"), os.Unsetenv("UBITOFU_ENV"), err); err != nil {
		return err
	}
	switch mode {
	case "capture":
		return capture(ctx, o)
	case "gate":
		return gate(ctx, o)
	case "applied":
		return applied(ctx, o)
	}
	return errors.New(usage)
}

// OpenTofu's TF_VAR_ names are often lower case.
var variable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// setEnvironment exports KEY=value lines and returns their names. It writes a
// command to mask each value to masks.
func setEnvironment(lines string, masks io.Writer) (names []string, err error) {
	scanner := bufio.NewScanner(strings.NewReader(lines))
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok || !variable.MatchString(name) {
			// The line may be a secret, so only its number is said.
			return nil, fmt.Errorf("env line %d is not NAME=value", n)
		}
		if value != "" {
			_, _ = fmt.Fprintln(masks, "::add-mask::"+value)
		}
		if err := os.Setenv(name, value); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, scanner.Err()
}

// gate refuses an apply while UniFi holds anything the code does not. When it lets
// one through, captures wait for a person until applied confirms that apply.
func gate(ctx context.Context, o options) error {
	l, err := open(ctx, o)
	if err != nil {
		return fmt.Errorf("do not apply: %w", err)
	}
	head, err := l.repo.git(ctx, nil, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("do not apply: %w", err)
	}
	tip, err := l.repo.remote(ctx, l.base)
	if err != nil {
		return fmt.Errorf("do not apply: %w", err)
	}
	// Older code may lack a capture, and looks like a change back.
	if tip != head {
		return fmt.Errorf("do not apply: this is commit %.12s, and %s is now at %.12s; deploy that one", head, l.base, cmp.Or(tip, "nothing"))
	}
	if err := l.inStep(ctx, o.plan); err != nil {
		return err
	}
	if err := l.repo.mark(ctx, l.branch("apply-failed"), "an apply was let through and has not been confirmed"+untilApplied); err != nil {
		return fmt.Errorf("do not apply: cannot record that an apply starts: %w", err)
	}
	return nil
}

// inStep checks that an apply, of the saved plan if one is given, undoes nothing
// in UniFi.
func (l loop) inStep(ctx context.Context, plan string) error {
	args := []string{"reconcile", "--config", l.config, "--dry-run", "--detailed-exitcode"}
	if plan == "" {
		if _, err := tofu(ctx, l.cfg.Workdir, "init", "-input=false", "-no-color", "-lockfile=readonly"); err != nil {
			return fmt.Errorf("do not apply: %w", err)
		}
	} else {
		args = append(args, "--plan", plan) // made here, so the providers are too
	}
	cmd := exec.CommandContext(ctx, l.ubitofu, args...)
	cmd.Stdout, cmd.Stderr = l.stdout, os.Stderr
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exit) && exit.ExitCode() == 4:
		return errors.New("do not apply: UniFi has changes that are not captured; run a capture and merge it first")
	case errors.As(err, &exit) && exit.ExitCode() == 3:
		return errors.New("do not apply: the report above needs a person")
	}
	return fmt.Errorf("do not apply: the check did not finish: %w", err)
}
