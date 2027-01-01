package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"idd/internal/controller"
	"idd/internal/generation"
	"idd/internal/github"
)

const usage = "usage: issue-dev retry-issue OWNER/REPO NUMBER; issue-dev schedule-initial|schedule-investigations OWNER/REPO; issue-dev detect-issue|detect-pr OWNER/REPO < node.json; issue-dev detect|run issue|pr OWNER/REPO NUMBER; issue-dev reap OWNER/REPO"

func setting(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func allowlisted(config, repo string) bool {
	if !github.ValidRepo(repo) {
		return false
	}
	data, err := os.ReadFile(filepath.Join(config, "repos"))
	return err == nil && slices.Contains(strings.Split(string(data), "\n"), repo)
}

func run(ctx context.Context, args []string) int {
	if len(args) > 0 && args[0] == "inspect-legacy-copy" {
		return inspectLegacyCopy(os.Stdout, os.Stderr, args[1:])
	}
	home := os.Getenv("HOME")
	config := setting("ISSUE_DEV_CONFIG", filepath.Join(setting("XDG_CONFIG_HOME", home+"/.config"), "issue-dev"))
	e := controller.Engine{
		State:  setting("ISSUE_DEV_STATE", filepath.Join(setting("XDG_STATE_HOME", home+"/.local/state"), "issue-dev")),
		Config: config, Prompts: setting("ISSUE_DEV_PROMPTS", config), Launcher: setting("ISSUE_DEV_LAUNCHER", os.Args[0]),
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
	}
	executable, err := os.Executable()
	if err != nil {
		return 1
	}
	e.Runtime = filepath.Join(filepath.Dir(executable), "..", "share", "issue-dev")
	if len(args) > 0 {
		switch args[0] {
		case "_managed":
			return managed(ctx, e, args[1:])
		case "generation-status":
			return generationStatus(e, args[1:])
		case "verify-autopilot":
			return runAction(ctx, e, args)
		}
	}
	if err := generation.RequireLegacy(e.State); err != nil {
		e.Log("%v", err)
		return 1
	}
	return runAction(ctx, e, args)
}

func runAction(ctx context.Context, e controller.Engine, args []string) int {
	arg := func(i int) string {
		if i < len(args) {
			return args[i]
		}
		return ""
	}
	action := arg(0)
	if !e.Enabled() {
		if action == "retry-issue" || action == "verify-autopilot" || action == "verify-evidence" {
			e.Log("automation is disabled")
			return 1
		}
		return 0
	}
	e.Repo = arg(1)
	if action == "detect" || action == "run" {
		e.Repo = arg(2)
	}
	allowed := allowlisted(e.Config, e.Repo)
	switch action {
	case "retry-issue":
		n := number(arg(2))
		if !allowed || !n.Valid() {
			e.Log("usage: issue-dev retry-issue OWNER/REPO NUMBER")
			return 2
		}
		return e.RetryInitial(ctx, n)
	case "verify-evidence":
		return verifyEvidence(ctx, e, args, allowed)
	case "verify-autopilot":
		p, n := number(arg(2)), number(arg(3))
		if !allowed || !p.Valid() || !n.Valid() {
			return 2
		}
		client, err := github.New(e.Repo, e.Runtime, e.State, e.Config)
		if err == nil && controller.VerifyAutopilot(ctx, client, e.State, e.Repo, p, n) {
			return 0
		}
		return 1
	case "detect", "run":
		kind, n := arg(1), number(arg(3))
		if !allowed || !n.Valid() || (kind != "issue" && kind != "pr") {
			e.Log("invalid event")
			return 2
		}
		if action == "detect" {
			if kind == "issue" {
				return e.DetectInitial(ctx, n)
			}
			return e.DetectPR(ctx, n, "")
		}
		var parent github.Number
		if kind == "issue" && arg(7) != "" {
			parent = number(arg(7))
			if !parent.Valid() || arg(4) != "issue" || arg(5) != n.String() || arg(6) == "" {
				return 2
			}
		}
		return e.RunWorker(ctx, kind, n, arg(4), arg(5), arg(6), parent)
	case "schedule-investigations", "schedule-initial", "reconcile-issues", "reap", "detect-pr", "detect-issue":
		if !allowed {
			e.Log("repository is not allowed")
			return 2
		}
	default:
		e.Log("%s", usage)
		return 2
	}
	switch action {
	case "schedule-investigations":
		client, err := github.New(e.Repo, e.Runtime, e.State, e.Config)
		if err != nil {
			return 2
		}
		return (controller.Investigation{State: e.State, Repo: e.Repo, API: client, Stderr: e.Stderr}).Run(ctx)
	case "schedule-initial":
		return e.ScheduleInitial(ctx)
	case "reconcile-issues":
		initial := e.ReconcileInitial(ctx)
		pr := e.ReconcilePRReceipts(ctx)
		if initial != 0 || pr != nil {
			return 1
		}
		return 0
	case "reap":
		if e.Reap(ctx) != nil {
			return 1
		}
		return 0
	}
	const maxCandidate = 8 * 1024 * 1024
	raw, err := io.ReadAll(io.LimitReader(e.Stdin, maxCandidate+1))
	if action == "detect-issue" {
		if err == nil && len(raw) <= maxCandidate {
			value, err := e.Legacy(ctx, string(raw), "issue_candidate_number")
			if n := number(value); err == nil && n.Valid() {
				return e.DetectInitial(ctx, n)
			}
		}
		e.Log("invalid Issue candidate for %s", e.Repo)
		return 2
	}
	if err == nil && len(raw) <= maxCandidate {
		value, err := e.Legacy(ctx, string(raw), "pr_candidate_snapshot")
		if err == nil {
			n, err := controller.PRCandidateNumber(value)
			if err == nil && n.Valid() {
				return e.DetectPR(ctx, n, value)
			}
			e.Log("invalid PR number")
			return 2
		}
	}
	e.Log("invalid or incomplete PR candidate for %s", e.Repo)
	return 2
}

func number(value string) github.Number {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || strconv.FormatInt(n, 10) != value {
		return 0
	}
	return github.Number(n)
}

func main() {
	syscall.Umask(0077)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}
