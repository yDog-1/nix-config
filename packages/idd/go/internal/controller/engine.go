package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"idd/internal/command"
	"idd/internal/github"
	"idd/internal/workerprofile"
)

type Engine struct {
	State, Config, Repo, Launcher, Runtime, Prompts string
	Stdin                                           io.Reader
	Stdout, Stderr                                  io.Writer
	SubmitWorker                                    func(string, []string, func(string) error) error
	ConfirmExit                                     func()
	WorkerProfiles                                  workerprofile.Profiles // nil for standalone invocations
}

func (e Engine) Log(format string, args ...any) {
	fmt.Fprintf(e.Stderr, "issue-dev "+format+"\n", args...)
}

func (e Engine) Enabled() bool { return enabled(e.State) }

// confirmExit settles the generation claim, not the attempt. Call only after
// a known no-start or confirmed exit with the existing journal write complete.
func (e Engine) confirmExit(ctx context.Context) {
	if ctx.Err() == nil && e.ConfirmExit != nil {
		e.ConfirmExit()
	}
}

func eventDigest(value string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(value))) }

// Legacy is the adapter for the existing normalization and CLI protocol.
// Operations are fixed at the call site and selected by an explicit allowlist
// in the helper; inputs are passed by stdin or as quoted positional arguments.
func (e Engine) Legacy(ctx context.Context, input string, op string, args ...string) (string, error) {
	return e.adapter(ctx, input, false, op, args...)
}

func (e Engine) adapter(ctx context.Context, input string, observer bool, op string, args ...string) (string, error) {
	if !github.ValidRepo(e.Repo) {
		return "", errors.New("invalid managed repository")
	}
	mode := "normal"
	if observer {
		mode = "observer"
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	argv := []string{"--noprofile", "--norc", filepath.Join(e.Runtime, "go-adapter.sh"), e.Runtime, e.Repo, e.State, e.Config, mode, op}
	argv = append(argv, args...)
	if op == "pr_snapshot" || op == "pr_candidate_snapshot" {
		policy, err := json.Marshal(loadOrdinaryCheckPolicy(e.State, e.Repo))
		if err != nil {
			return "", err
		}
		argv = append(argv, string(policy))
	}
	return command.Capture(ctx, strings.NewReader(input), "bash", argv...)
}

// LaunchWorker hands off to herdr rather than detaching a local process. The
// dispatch is only a comparison token; the worker reselects under its locks.
func (e Engine) LaunchWorker(ctx context.Context, kind string, number github.Number, role string, id github.Number, dispatch string, parent github.Number) error {
	clone, err := e.launchClone(ctx)
	if err != nil {
		return err
	}
	item := fmt.Sprintf("%s/%s#%s", e.Repo, role, id)
	args := []string{"run", "--bg", "--rm", "--no-parent", "--no-notify", "--name", "id-" + eventDigest(item)[:24], "--cwd", clone,
		"--label", "herdr.space=" + e.Repo, "--label", "herdr.tab=" + item, "--label", "issue-dev.managed=true", "--", e.Launcher}
	request := []string{"run", kind, e.Repo, number.String(), role, id.String(), dispatch}
	if kind == "issue" && parent.Valid() {
		request = append(request, parent.String())
	}
	launch := func(token string) error {
		if token != "" {
			args = append(args, "_worker", token)
		}
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		cmd := command.Process(ctx, "hc", append(args, request...)...)
		cmd.Stdout, cmd.Stderr = e.Stdout, e.Stderr
		return cmd.Run()
	}
	if e.SubmitWorker != nil {
		return e.SubmitWorker(item, request, launch)
	}
	return launch("")
}

func (e Engine) launchClone(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	root, err := command.Run(ctx, "ghq", "root")
	if err != nil || root == "" {
		return "", errors.New("ghq root unavailable")
	}
	clone := filepath.Join(root, "github.com", e.Repo)
	origin, err := command.Run(ctx, "git", "-c", "core.hooksPath=/dev/null", "-C", clone, "config", "--get", "remote.origin.url")
	if err != nil {
		return "", err
	}
	switch origin {
	case "https://github.com/" + e.Repo + ".git", "https://github.com/" + e.Repo,
		"git@github.com:" + e.Repo + ".git", "git@github.com:" + e.Repo, "ssh://git@github.com/" + e.Repo + ".git", "ssh://git@github.com/" + e.Repo:
	default:
		e.Log("unexpected origin for %s", e.Repo)
		return "", errors.New("unexpected origin")
	}
	_, err = command.Run(ctx, "git", "-c", "core.hooksPath=/dev/null", "-C", clone, "rev-parse", "--path-format=absolute", "--git-common-dir")
	return clone, err
}
