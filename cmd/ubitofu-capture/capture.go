// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"oddparts.dev/ubitofu/internal/base"
	"oddparts.dev/ubitofu/internal/config"
	"oddparts.dev/ubitofu/internal/controller"
	"oddparts.dev/ubitofu/internal/module"
)

// Committed with each capture, so merging one accepts the versions it was made with.
const versionsName = "ubitofu.versions.json"

// loop is one run in a checkout.
type loop struct {
	options
	cfg  config.Config
	repo repo
	path string // the workdir, relative to the repository
}

func open(ctx context.Context, o options) (loop, error) {
	cfg, err := config.Load(o.config, os.LookupEnv)
	if err != nil {
		return loop{}, fmt.Errorf("config: %w", err)
	}
	r := repo{dir: cfg.Workdir, token: o.token}
	top, err := r.git(ctx, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return loop{}, err
	}
	dir, err := filepath.EvalSymlinks(cfg.Workdir)
	if err != nil {
		return loop{}, err
	}
	path, err := filepath.Rel(top, dir)
	if err != nil {
		return loop{}, err
	}
	r.dir = top
	return loop{options: o, cfg: cfg, repo: r, path: path}, nil
}

func (l loop) branch(name string) string { return l.prefix + "/" + name }

// capture runs ubitofu and proposes what it wrote. It never applies.
func capture(ctx context.Context, o options) error {
	l, err := open(ctx, o)
	if err != nil {
		return err
	}
	f, err := newForge(o)
	if err != nil {
		return err
	}
	if dirty, err := l.repo.dirty(ctx); err != nil || len(dirty) > 0 {
		return errors.Join(err, dirtyError(dirty))
	}
	head, err := l.repo.git(ctx, nil, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	info, err := l.connect(ctx, l.cfg)
	if err != nil {
		return err
	}
	if _, err := tofu(ctx, l.cfg.Workdir, "init", "-input=false", "-no-color", "-lockfile=readonly"); err != nil {
		return err
	}
	before, err := plan(ctx, l.cfg.Workdir)
	if err != nil {
		return err
	}
	if err := l.releasedBefore(ctx, f); err != nil {
		return err
	}
	rep, err := l.reconcile(ctx)
	if err != nil {
		return err
	}

	var files []string
	for _, name := range rep.Outcome.Payload.ChangedPaths {
		files = append(files, filepath.ToSlash(filepath.Join(l.path, name)))
	}
	if len(files) == 0 {
		return l.nothing(ctx, f, rep)
	}
	reasons, err := l.reasons(ctx, rep, files, before, info)
	if err != nil {
		return err
	}
	versions, changed, err := l.versions(ctx, info)
	if err != nil {
		return err
	}
	if changed != "" {
		reasons = append(reasons, changed)
	}
	if versions != nil {
		if err := os.WriteFile(filepath.Join(l.cfg.Workdir, versionsName), versions, 0o644); err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(filepath.Join(l.path, versionsName)))
	}
	upkeep := !slices.ContainsFunc(files, func(n string) bool { return filepath.Base(n) != base.Name })
	return l.submit(ctx, f, head, rep, files, reasons, upkeep)
}

// The trailers record on a proposal which deletions a person released and which
// the limit still holds.
const releaseTrailer, holdTrailer = "Allow-Delete: ", "Hold-Delete: "

// releasedBefore keeps the releases and holds of the open proposals: a later run
// would otherwise refuse the same deletions and drop the proposal, or let the rest
// of a batch pass once some of it is back. A release does not cover a change to
// the code since that proposal was made.
func (l *loop) releasedBefore(ctx context.Context, f forge) error {
	for _, name := range []string{"auto", "review"} {
		sha, err := l.repo.botBranch(ctx, l.branch(name))
		if errors.Is(err, errPersonsCommits) || err == nil && sha == "" {
			continue
		} else if err != nil {
			return err
		}
		// A closed pull request takes its releases with it.
		if p, err := f.open(ctx, l.branch(name), l.base); err != nil || p == nil {
			if err != nil {
				return err
			}
			continue
		}
		message, err := l.repo.git(ctx, nil, "log", "-1", "--format=%B", sha)
		if err != nil {
			return err
		}
		moved, err := l.repo.git(ctx, nil, "diff", "--name-only", sha+"^", "HEAD", "--", l.cfg.Workdir)
		same := err == nil && moved == ""
		typed := slices.Clone(l.allowDelete)
		for line := range strings.Lines(message) {
			line = strings.TrimSpace(line)
			if address, ok := strings.CutPrefix(line, releaseTrailer); ok && !slices.Contains(typed, address) {
				l.releasedDelete = append(l.releasedDelete, address)
				if same {
					l.allowDelete = append(l.allowDelete, address)
				}
			}
			if address, ok := strings.CutPrefix(line, holdTrailer); ok {
				l.holdDelete = append(l.holdDelete, address)
			}
		}
	}
	return nil
}

func dirtyError(dirty []string) error {
	if len(dirty) == 0 {
		return nil
	}
	return fmt.Errorf("the checkout is not clean: %s; commit, remove or ignore these first", strings.Join(dirty, ", "))
}

// reconcile runs ubitofu. Exit 3 has a report and may have written files.
func (l loop) reconcile(ctx context.Context) (report, error) {
	var rep report
	tmp, err := os.MkdirTemp("", "ubitofu-report-")
	if err != nil {
		return rep, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	out := filepath.Join(tmp, "report.json")
	args := []string{"reconcile", "--config", l.config, "--format", "json", "--output", out}
	for _, address := range l.allowDelete {
		args = append(args, "--allow-delete", address)
	}
	for _, address := range l.holdDelete {
		args = append(args, "--hold-delete", address)
	}
	for _, address := range l.releasedDelete {
		args = append(args, "--released-delete", address)
	}
	cmd := exec.CommandContext(ctx, l.ubitofu, args...)
	cmd.Stdout, cmd.Stderr = l.stdout, os.Stderr
	var exit *exec.ExitError
	if err := cmd.Run(); err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 3) {
		return rep, fmt.Errorf("ubitofu reconcile: %w", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return rep, err
	}
	return rep, json.Unmarshal(data, &rep)
}

// reasons says why a person has to merge this capture, if anything does.
func (l loop) reasons(ctx context.Context, rep report, files []string, before map[string]change, info controllerInfo) ([]string, error) {
	var out []string
	if slices.ContainsFunc(rep.Outcome.Items, func(i item) bool { return i.Reason == "secret_variable_needed" }) {
		out = append(out, "a new object needs a secret")
	}
	dirty, err := l.repo.dirty(ctx)
	if err != nil {
		return nil, err
	}
	for _, name := range dirty {
		if !slices.Contains(files, name) {
			out = append(out, "a file changed that ubitofu did not report, and it is left out: "+name)
		}
	}
	after, err := plan(ctx, l.cfg.Workdir)
	if err != nil {
		// The error stays in the log: a provider may quote a value in it.
		_, _ = fmt.Fprintln(l.stdout, err)
		out = append(out, "tofu plan fails with the captured files; the run's log says how")
	} else {
		m, err := module.Load(l.cfg.Workdir)
		if err != nil {
			return nil, err
		}
		out = append(out, unsettled(m.ReadsClock(), before, after, rep.captured())...)
	}
	failed, err := l.repo.marker(ctx, l.branch("apply-failed"))
	if err != nil {
		return nil, err
	}
	if failed != "" {
		out = append(out, strings.TrimSpace(failed))
	}
	// A controller that has just restarted may not list everything yet.
	switch {
	case l.minUptime <= 0:
	case info.uptime <= 0:
		out = append(out, "the controller does not say how long it has been up, so it may have just restarted")
	case info.uptime < l.minUptime:
		out = append(out, fmt.Sprintf("the controller restarted %s ago", info.uptime.Round(time.Minute)))
	}
	return out, nil
}

// versions returns the new versions file, nil if it is as it was, and what changed
// since a capture was last merged. Before the first one nothing can have.
func (l loop) versions(ctx context.Context, info controllerInfo) ([]byte, string, error) {
	out, err := exec.CommandContext(ctx, l.ubitofu, "--version").Output()
	if err != nil {
		return nil, "", fmt.Errorf("ubitofu --version: %w", err)
	}
	now := map[string]string{
		"ubitofu": strings.TrimSpace(strings.TrimPrefix(string(out), "ubitofu ")), "controller": info.version,
	}
	lock, diags := hclparse.NewParser().ParseHCLFile(filepath.Join(l.cfg.Workdir, ".terraform.lock.hcl"))
	if diags.HasErrors() {
		return nil, "", fmt.Errorf("read the dependency lock file: %w", diags)
	}
	body, ok := lock.Body.(*hclsyntax.Body)
	if !ok {
		return nil, "", errors.New("the dependency lock file is not HCL")
	}
	for _, b := range body.Blocks {
		if a := b.Body.Attributes["version"]; a != nil && b.Type == "provider" && len(b.Labels) == 1 {
			if v, diags := a.Expr.Value(nil); !diags.HasErrors() {
				now[b.Labels[0]] = v.AsString()
			}
		}
	}
	data, err := json.MarshalIndent(now, "", "  ")
	if err != nil {
		return nil, "", err
	}
	data = append(data, '\n')
	was, err := os.ReadFile(filepath.Join(l.cfg.Workdir, versionsName))
	if errors.Is(err, fs.ErrNotExist) {
		return data, "", nil
	}
	if err != nil || string(was) == string(data) {
		return nil, "", err
	}
	var old map[string]string
	if err := json.Unmarshal(was, &old); err != nil {
		return nil, "", fmt.Errorf("%s: %w", versionsName, err)
	}
	var changed []string
	for name, version := range now {
		if old[name] != version {
			changed = append(changed, fmt.Sprintf("%s %s is now %s", name, old[name], version))
		}
	}
	slices.Sort(changed)
	return data, "first capture since an upgrade: " + strings.Join(changed, ", "), nil
}

// nothing handles a run that wrote no file: any proposal still open is stale.
func (l loop) nothing(ctx context.Context, f forge, rep report) error {
	for _, name := range []string{"auto", "review"} {
		if err := l.drop(ctx, f, l.branch(name)); err != nil {
			return err
		}
	}
	attention := rep.attention()
	if len(attention) == 0 {
		return l.repo.mark(ctx, l.branch("notified"), "")
	}
	return l.tell(ctx, "UniFi needs you", items(attention), l.runURL, items(attention))
}

// drop closes and deletes a proposal branch, unless a person has committed to it.
func (l loop) drop(ctx context.Context, f forge, branch string) error {
	sha, err := l.repo.botBranch(ctx, branch)
	switch {
	case errors.Is(err, errPersonsCommits), err == nil && sha == "":
		return nil
	case err != nil:
		return err
	}
	if err := f.close(ctx, branch, l.base); err != nil {
		return err
	}
	return l.repo.push(ctx, "", branch, sha)
}

// submit pushes the capture to its branch, opens the pull request and merges it if it may.
func (l loop) submit(ctx context.Context, f forge, head string, rep report, files, reasons []string, upkeep bool) error {
	// Captures that can merge and those that need a person never share a branch.
	branch, other := l.branch("auto"), l.branch("review")
	if len(reasons) > 0 {
		branch, other = other, branch
	}
	title := rep.title(upkeep)
	message := title + "\n\n" + rep.Outcome.Summary + "\n"
	for _, i := range rep.Outcome.Items {
		if i.Reason == "controller_resource_deleted" && slices.Contains(slices.Concat(l.allowDelete, l.releasedDelete), i.Address) {
			message += "\n" + releaseTrailer + i.Address
		}
	}
	captures, err := base.Load(filepath.Join(l.cfg.Workdir, base.Name))
	if err != nil {
		return err
	}
	for _, address := range captures.Held {
		message += "\n" + holdTrailer + address
	}
	sha, err := l.repo.commit(ctx, files, message)
	if err != nil {
		return err
	}
	was, err := l.repo.botBranch(ctx, branch)
	if errors.Is(err, errPersonsCommits) {
		message := branch + " has a person's commits, so the new capture was not pushed. Merge or delete that branch."
		return l.tell(ctx, "UniFi capture waits for you", message, l.runURL, message+sha)
	}
	if err != nil {
		return err
	}
	// An identical commit on the same base is left alone, so its checks do not run again.
	same := false
	if was != "" {
		a, errA := l.repo.git(ctx, nil, "rev-parse", was+"^{tree}", was+"^")
		b, errB := l.repo.git(ctx, nil, "rev-parse", sha+"^{tree}", sha+"^")
		if err := errors.Join(errA, errB); err != nil {
			return err
		}
		same = a == b
	}
	if same {
		sha = was
	} else if err := l.repo.push(ctx, sha, branch, was); err != nil {
		return err
	}
	if err := l.drop(ctx, f, other); err != nil {
		return err
	}
	p, err := f.propose(ctx, branch, l.base, title, rep.body(reasons))
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(l.stdout, "proposed", p.URL)

	merged, waiting := false, false
	var failed []string
	if l.automerge && len(reasons) == 0 {
		if waiting, failed, err = l.statuses(ctx, f, sha); err != nil {
			return err
		}
	}
	switch {
	case !l.automerge || len(reasons) > 0:
	case len(failed) > 0:
		reasons = []string{"not merged, because a required status failed: " + strings.Join(failed, ", ")}
	case waiting:
		_, _ = fmt.Fprintln(l.stdout, "not merged yet, a required status has not passed; the next run tries again")
	default:
		err = f.merge(ctx, p.Number, l.mergeMethod, sha, func() error {
			// The plan was checked against head; if the base moved, the next run checks again.
			now, err := l.repo.remote(ctx, l.base)
			if err == nil && now != head {
				err = errBaseMoved
			}
			return err
		})
		if errors.Is(err, errBaseMoved) || errors.Is(err, errNotYet) && !same {
			// Its checks have only just started: the next run merges it, or says why not.
			_, _ = fmt.Fprintln(l.stdout, "not merged yet, the next run tries again:", err)
			waiting = true
		} else if err != nil {
			reasons = []string{"the merge failed: " + err.Error()}
		} else {
			merged = true
			// The forge may have deleted the branch itself.
			if left, err := l.repo.remote(ctx, branch); err != nil {
				return err
			} else if left == sha {
				if err := l.repo.push(ctx, "", branch, sha); err != nil {
					return err
				}
			}
			_, _ = fmt.Fprintln(l.stdout, "merged", p.URL)
		}
	}
	attention := rep.attention()
	if merged && len(attention) == 0 {
		return l.repo.mark(ctx, l.branch("notified"), "")
	}
	if waiting && len(attention) == 0 {
		return nil
	}
	news := strings.TrimSpace(rep.Outcome.Summary + "\n" + strings.Join(reasons, "\n") + "\n" + items(attention))
	// The tree, not the commit: the same proposal tomorrow is not news.
	tree, err := l.repo.git(ctx, nil, append([]string{"ls-tree", sha, "--"}, files...)...)
	if err != nil {
		return err
	}
	subject := "UniFi capture needs you"
	if merged {
		subject = "UniFi captured; something else needs you"
	}
	return l.tell(ctx, subject, news, p.URL, news+tree)
}

// statuses says whether a required status of the proposal's own commit has yet to
// pass, and which failed.
func (l loop) statuses(ctx context.Context, f forge, sha string) (waiting bool, failed []string, err error) {
	if len(l.requireStatus) == 0 {
		return false, nil, nil
	}
	states, err := f.statuses(ctx, sha)
	for _, name := range l.requireStatus {
		switch states[name] {
		case "success":
		case "", "pending":
			waiting = true
		default:
			failed = append(failed, name)
		}
	}
	return waiting, failed, err
}

// items names what needs a person, without any value.
func items(list []item) string {
	var lines []string
	for _, i := range list {
		lines = append(lines, i.Reason+" "+i.subject())
	}
	return strings.Join(lines, "\n")
}

// tell runs the notification hook, once for each distinct piece of news.
func (l loop) tell(ctx context.Context, title, message, url, news string) error {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(title+news)))
	last, err := l.repo.marker(ctx, l.branch("notified"))
	if err != nil || strings.TrimSpace(last) == digest {
		return err
	}
	if err := notify(ctx, l.options, title, message, url); err != nil {
		return err
	}
	return l.repo.mark(ctx, l.branch("notified"), digest)
}

// hookVariable matches what the hook gets of the environment.
var hookVariable = regexp.MustCompile(`^(PATH|HOME|TMPDIR|TZ|LANG|LANGUAGE|LC_.*|NOTIFY_.*|` +
	`SSL_CERT_FILE|SSL_CERT_DIR|CURL_CA_BUNDLE|(?i:https?_proxy|all_proxy|no_proxy))$`)

// notify hands the hook its text in the environment, never in the command.
func notify(ctx context.Context, o options, title, message, url string) error {
	_, _ = fmt.Fprintf(o.stdout, "%s\n%s\n%s\n", title, message, url)
	if o.notify == "" {
		return nil
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", o.notify)
	// Nothing else: the job's own variables hold what reaches the controller and the state.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return !hookVariable.MatchString(name)
	})
	cmd.Env = append(cmd.Env, "UBITOFU_TITLE="+title, "UBITOFU_MESSAGE="+message, "UBITOFU_URL="+url)
	cmd.Stdout, cmd.Stderr = o.stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("the notification command: %w", err)
	}
	return nil
}

const untilApplied = "; a person checks each capture until an apply succeeds"

// applied reads UniFi back after an apply. A failed apply, or one that did not
// stick, sends every capture to a person until one succeeds.
func applied(ctx context.Context, o options) error {
	if o.outcome != "success" && o.outcome != "failure" {
		return errors.New("applied needs --outcome success or failure")
	}
	l, err := open(ctx, o)
	if err != nil {
		return err
	}
	marker := l.branch("apply-failed")
	why := "the last apply failed"
	var check error
	if o.outcome == "success" {
		if check = l.inStep(ctx, ""); check == nil {
			return l.repo.mark(ctx, marker, "")
		}
		why = "the last apply did not stick"
	}
	err = errors.Join(l.repo.mark(ctx, marker, why+untilApplied),
		notify(ctx, o, "UniFi apply needs you", why, o.runURL))
	return errors.Join(err, check)
}

// controllerInfo is what the recipe needs to know about the controller itself.
type controllerInfo struct {
	version string
	uptime  time.Duration // 0 if it does not say
}

type connector = func(context.Context, *config.Config) (controller.Doer, func(error) bool, error)

func readController(connect connector) func(context.Context, config.Config) (controllerInfo, error) {
	return func(ctx context.Context, cfg config.Config) (controllerInfo, error) {
		var answer struct {
			Data []struct {
				Version string  `json:"version"`
				Uptime  float64 `json:"uptime"`
			} `json:"data"`
		}
		api, _, err := connect(ctx, &cfg)
		if err == nil {
			err = api.Do(ctx, http.MethodGet, "api/s/"+url.PathEscape(cfg.Site)+"/stat/sysinfo", nil, &answer)
		}
		if err != nil || len(answer.Data) == 0 || answer.Data[0].Version == "" {
			if err != nil {
				err = errors.New(cfg.Redact(err.Error()))
			}
			return controllerInfo{}, errors.Join(errors.New("cannot read the controller's version"), err)
		}
		return controllerInfo{answer.Data[0].Version, time.Duration(answer.Data[0].Uptime) * time.Second}, nil
	}
}
