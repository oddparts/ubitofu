// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Command ubitofu folds UniFi UI changes back into OpenTofu files.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"oddparts.dev/ubitofu/internal/client"
	"oddparts.dev/ubitofu/internal/config"
)

// version is set by the linker in release builds.
var version = "dev"

const (
	exitOK        = 0
	exitError     = 1
	exitUsage     = 2
	exitAttention = 3
	exitPending   = 4
)

const usage = `usage:
  ubitofu init --url URL [--dir DIR]
  ubitofu doctor
  ubitofu reconcile [--dry-run [--plan FILE]] [--detailed-exitcode] [--allow-delete ADDRESS]...
  ubitofu generate
  ubitofu --version

flags:
`

const exitCodes = `
exit codes:
  0  done
  1  error: controller, tofu, disk; or a doctor check failed
  2  usage or config error
  3  something needs a person; other objects may have been captured
  4  changes are pending, nothing needs a person (only with --detailed-exitcode)
`

type options struct {
	configPath       string
	format           string
	output           string
	timeout          time.Duration
	verbose          bool
	dryRun           bool
	detailedExitCode bool
	allowDelete      []string
	holdDelete       []string
	releasedDelete   []string
	plan             string
}

// outcome is what a run that did not fail has to say about the exit code.
type outcome struct {
	pending   bool
	attention bool
}

type runner interface {
	Reconcile(context.Context, config.Config, options) (outcome, error)
	Generate(context.Context, config.Config, options) (outcome, error)
}

var commands runner = shell{connect: client.New}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// Restore the default handlers, so a second signal kills a stuck run.
	context.AfterFunc(ctx, stop)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var opts options
	var scaffold scaffoldOptions
	var showVersion bool
	command := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	}

	flags := flag.NewFlagSet("ubitofu", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if command != "init" {
		flags.StringVar(&opts.configPath, "config", "ubitofu.toml", "config `file`")
		flags.DurationVar(&opts.timeout, "timeout", 10*time.Minute, "give up after this long")
	}
	if command != "init" && command != "doctor" {
		flags.StringVar(&opts.format, "format", "human", "report format: human or json")
		flags.StringVar(&opts.output, "output", "-", "report `file`, - for standard output")
		flags.BoolVar(&opts.verbose, "verbose", false, "say more")
	}
	flags.BoolVar(&showVersion, "version", false, "print the version and exit")
	if command == "init" {
		scaffold.register(flags)
	}
	if command == "reconcile" {
		flags.BoolVar(&opts.dryRun, "dry-run", false, "reconcile: report without writing")
		flags.BoolVar(&opts.detailedExitCode, "detailed-exitcode", false, "reconcile: exit 4 when changes are pending; needs --dry-run")
		flags.StringVar(&opts.plan, "plan", "", "reconcile: also check that UniFi is as it was when this saved plan `file` was made; needs --dry-run")
		addresses := func(into *[]string) func(string) error {
			return func(address string) error {
				if address == "" {
					return errors.New("empty address")
				}
				*into = append(*into, address)
				return nil
			}
		}
		flags.Func("allow-delete", "reconcile: allow removing the resource at `address`; repeatable", addresses(&opts.allowDelete))
		flags.Func("hold-delete", "reconcile: keep the resource at `address` until --allow-delete names it, "+
			"as after an unmerged run that held it; repeatable", addresses(&opts.holdDelete))
		flags.Func("released-delete", "reconcile: the resource at `address` was released with --allow-delete in an earlier, unmerged run; "+
			"needs complete lists, and unchanged code unless --allow-delete names it too; repeatable", addresses(&opts.releasedDelete))
	}
	help := func(w io.Writer) {
		_, _ = fmt.Fprint(w, usage)
		flags.VisitAll(func(f *flag.Flag) {
			value, text := flag.UnquoteUsage(f)
			if f.DefValue != "" && f.DefValue != "false" {
				text += " (default " + f.DefValue + ")"
			}
			_, _ = fmt.Fprintf(w, "  %-22s %s\n", "--"+f.Name+" "+value, text)
		})
		_, _ = fmt.Fprint(w, exitCodes)
	}
	fail := func(code int, format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "ubitofu: "+format+"\n", a...)
		return code
	}
	misuse := func(format string, a ...any) int {
		code := fail(exitUsage, format, a...)
		_, _ = fmt.Fprintln(stderr, `run "ubitofu --help" for usage`)
		return code
	}

	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		help(stdout)
		return exitOK
	} else if err != nil {
		return misuse("%v", err)
	}
	if showVersion {
		_, _ = fmt.Fprintln(stdout, "ubitofu", version)
		return exitOK
	}
	switch {
	case command == "":
		return misuse("expected a command first: init, doctor, reconcile or generate")
	case slices.Contains([]string{"rekey", "check", "inspect", "health"}, command):
		return misuse("%s was removed; the v0.12.0 release still has it", command)
	case !slices.Contains([]string{"init", "doctor", "reconcile", "generate"}, command):
		return misuse("unknown command %q", command)
	case flags.NArg() > 0:
		return misuse("unexpected argument %q", flags.Arg(0))
	case command != "init" && command != "doctor" && opts.format != "human" && opts.format != "json":
		return misuse("--format must be human or json")
	case command != "init" && opts.timeout <= 0:
		return misuse("--timeout must be positive")
	case opts.detailedExitCode && !opts.dryRun:
		return misuse("--detailed-exitcode needs --dry-run")
	case opts.plan != "" && !opts.dryRun:
		return misuse("--plan needs --dry-run")
	}

	switch command {
	case "init":
		if err := scaffold.check(); err != nil {
			return misuse("init: %v", err)
		}
		if err := scaffold.write(stdout); errors.Is(err, errNotEmpty) {
			return fail(exitUsage, "init: %v", err)
		} else if err != nil {
			return fail(exitError, "init: %v", err)
		}
		return exitOK
	case "doctor":
		ctx, cancel := context.WithTimeout(ctx, opts.timeout)
		defer cancel()
		return doctor(ctx, opts.configPath, client.New, stdout)
	}

	cfg, err := config.Load(opts.configPath, os.LookupEnv)
	if err != nil {
		return fail(exitUsage, "config: %v", err)
	}
	if _, err := validateOutput(opts, cfg); err != nil {
		return fail(exitUsage, "output: %v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()
	do := commands.Generate
	if command == "reconcile" {
		do = commands.Reconcile
	}
	result, err := do(ctx, cfg, opts)
	switch {
	case err != nil:
		return fail(exitError, "%s: %v", command, err)
	case result.attention:
		return exitAttention
	case result.pending && opts.detailedExitCode:
		return exitPending
	}
	return exitOK
}
