package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"idd/internal/command"
	"idd/internal/controller"
	"idd/internal/generation"
	"idd/internal/github"
	"idd/internal/statedir"
	"idd/internal/workerprofile"
)

func generationStatus(e controller.Engine, args []string) int {
	if len(args) != 0 {
		return 2
	}
	status, err := (generation.Deployment{State: e.State}).Status()
	if err != nil {
		return generationExit(e, err)
	}
	fmt.Fprintln(e.Stdout, status)
	return 0
}

func generationExit(e controller.Engine, err error) int {
	e.Log("%v", err)
	if errors.Is(err, generation.ErrBusy) {
		return 0
	}
	return 1
}

func immutableConfig(e controller.Engine) bool {
	if !generation.StorePath(e.Config) || e.Prompts != filepath.Join(e.Config, "prompts") {
		return false
	}
	var repos string
	for _, name := range []string{"repos", "prompts/implement.md", "prompts/review.md"} {
		path := filepath.Join(e.Config, name)
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || resolved != path {
			return false
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 1<<20 {
			return false
		}
		if name == "repos" {
			raw, err := os.ReadFile(path)
			if err != nil || !strings.HasSuffix(string(raw), "\n") {
				return false
			}
			repos = strings.TrimSuffix(string(raw), "\n")
		}
	}
	seen := map[string]bool{}
	for _, repo := range strings.Split(repos, "\n") {
		key := strings.ToLower(repo)
		if !github.ValidRepo(repo) || seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

func ownerAccount(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	login, err := command.Run(ctx, "gh", "api", "user", "--jq", ".login")
	return err == nil && login == "yDog-1"
}

func managed(ctx context.Context, e controller.Engine, args []string) int {
	if len(args) == 0 {
		return 2
	}
	action := args[0]
	if action == "inspect-legacy-copy" {
		return inspectLegacyCopy(e.Stdout, e.Stderr, args[1:])
	}
	if action == "project-sync" {
		if !immutableConfig(e) || !filepath.IsAbs(e.State) {
			e.Log("project-sync: invalid managed configuration")
			return 1
		}
		return projectSync(ctx, e, args[1:])
	}
	if legacy := os.Getenv("ISSUE_DEV_LEGACY_STATE"); legacy != "" {
		path := generation.Dir(legacy)
		_, err := os.Lstat(path)
		switch {
		case err == nil:
			e.Log("legacy generation exists at %s; preserve both state directories and use a compatible launcher for the enrolled deployment", path)
			return 1
		case !errors.Is(err, os.ErrNotExist):
			e.Log("cannot check legacy generation at %s: %v; resolve access before using managed state", path, err)
			return 1
		}
	}
	if action == "generation-status" {
		return generationStatus(e, args[1:])
	}
	root := filepath.Dir(filepath.Dir(e.Launcher))
	if !generation.StorePath(root) || e.Launcher != filepath.Join(root, "bin", "issue-dev") || !immutableConfig(e) || !filepath.IsAbs(e.State) {
		e.Log("invalid immutable generation launcher or configuration")
		return 1
	}
	profiles, err := workerprofile.Load(root, e.Config)
	if err != nil {
		e.Log("invalid managed worker configuration: %v", err)
		return 1
	}
	e.WorkerProfiles = profiles
	d := generation.Deployment{State: e.State, Root: root, Pin: func(path string) error {
		pin, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		_, err := command.Run(pin, "nix-store", "--store", "daemon", "--realise", root, "--add-root", path, "--indirect")
		return err
	}}
	switch action {
	case "enroll-generation":
		if len(args) != 1 {
			return 2
		}
		if err := d.Enroll(); err != nil {
			return generationExit(e, err)
		}
		return 0
	case "verify-autopilot":
		return runAction(ctx, e, args)
	case "_worker":
		if len(args) < 3 || args[2] != "run" {
			return 2
		}
		return managedWorker(ctx, e, d, args[1], args[2:])
	case "_poll":
		if len(args) != 2 || !generation.StorePath(args[1]) || os.Getenv(generation.PollFD) != "" {
			return 2
		}
	case "verify-evidence":
		if os.Getenv(generation.PollFD) != "" {
			e.Log("verify-evidence is a manual action, not a poll hook")
			return 1
		}
	case "retry-issue", "detect", "detect-issue", "detect-pr", "reconcile-issues", "reap", "schedule-initial", "schedule-investigations":
	default:
		e.Log("use the generation launcher to poll or dispatch; workers require an admitted request")
		return 2
	}
	if !e.Enabled() {
		if action == "retry-issue" || action == "verify-evidence" {
			return runAction(ctx, e, args)
		}
		return 0
	}
	inherited := os.Getenv(generation.PollFD) != ""
	file, closeLock, err := d.Dispatch(inherited)
	if err != nil {
		if action == "verify-evidence" && errors.Is(err, generation.ErrBusy) {
			e.Log("verification deferred: another managed action is active")
			return 1
		}
		return generationExit(e, err)
	}
	defer closeLock()
	os.Unsetenv(generation.PollFD)
	if action == "verify-evidence" {
		// Verification shares deployment serialization, not worker claims,
		// generation adoption, or the implementation reservation.
		if err := d.RequireCurrent(); err != nil {
			return generationExit(e, err)
		}
		return runAction(ctx, e, args)
	}
	if action != "_poll" {
		// Poll hooks share the poll's flock, not each other's action slot.
		// Serialize mutations even if a poll engine invokes hooks in parallel.
		lock, err := statedir.TryLock(generation.Dir(e.State), "action.lock")
		if err != nil {
			return generationExit(e, err)
		}
		defer lock.Close()
	}
	if !e.Enabled() {
		return 0
	}
	// An inherited lock grants serialization, not authorization. Each
	// hook uses the current gh credential, which may have changed since
	// the poll started (or since the preceding hook).
	if !ownerAccount(ctx) {
		e.Log("%s requires the yDog-1 GitHub CLI account", action)
		return 1
	}
	if err := d.Prepare(!inherited); err != nil {
		return generationExit(e, err)
	}
	if action == "_poll" {
		cmd := command.Process(ctx, args[1])
		cmd.ExtraFiles = []*os.File{file}
		cmd.Env = append(cmd.Env, generation.PollFD+"=3")
		cmd.Stdout, cmd.Stderr = e.Stdout, e.Stderr
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() > 0 {
				return exit.ExitCode()
			}
			return generationExit(e, err)
		}
		return 0
	}
	permitted := func() bool { return e.Enabled() && ctx.Err() == nil }
	e.SubmitWorker = func(key string, request []string, launch func(string) error) error {
		if !permitted() {
			return errors.New("dispatch stopped before worker admission")
		}
		err := d.Queue(key, request, permitted, launch)
		if err != nil {
			e.Log("worker handoff: %v", err)
		}
		return err
	}
	return runAction(ctx, e, args)
}

func managedWorker(ctx context.Context, e controller.Engine, d generation.Deployment, token string, request []string) int {
	finish, err := d.Start(token, request)
	if err != nil {
		return generationExit(e, err)
	}
	// No work has happened yet. Disabled automation or a rejected account
	// may consume the queued request, but can never start Pi or publish.
	settled, code := true, 0
	if e.Enabled() {
		if !ownerAccount(ctx) {
			e.Log("worker requires the yDog-1 GitHub CLI account")
			code = 1
		} else {
			settled = false
			e.ConfirmExit = func() { settled = true }
			code = runAction(ctx, e, request)
			settled = settled || code == 0
		}
	}
	if err := finish(settled && ctx.Err() == nil); err != nil {
		return generationExit(e, err)
	}
	return code
}
