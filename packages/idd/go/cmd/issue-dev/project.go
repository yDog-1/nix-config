package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"idd/internal/controller"
	"idd/internal/project"
)

func projectSync(ctx context.Context, e controller.Engine, args []string) int {
	if len(args) < 1 || len(args) > 2 || !filepath.IsAbs(args[0]) || len(args) == 2 && args[1] != "--show-plan" {
		e.Log("usage: issue-dev project-sync /absolute/path/to/project.json [--show-plan]")
		return 2
	}
	show := len(args) == 2
	c, err := project.Load(args[0])
	if errors.Is(err, os.ErrNotExist) && !show {
		return 0
	}
	if err != nil {
		e.Log("project-sync: %v", err)
		return 1
	}
	if !c.Enabled {
		return 0
	}
	if legacy := os.Getenv("ISSUE_DEV_LEGACY_STATE"); legacy != "" {
		if _, err := os.Lstat(filepath.Join(legacy, "generation")); !errors.Is(err, os.ErrNotExist) {
			e.Log("project-sync: cannot verify a single active idd deployment")
			return 1
		}
	}
	if show {
		dry := true
		c.DryRun = &dry
	}
	managed, err := os.ReadFile(filepath.Join(e.Config, "repos"))
	if err != nil {
		e.Log("project-sync: idd repository allowlist unavailable")
		return 1
	}
	repos, err := project.SelectRepos(c, strings.Fields(string(managed)))
	if err != nil {
		e.Log("project-sync: %v", err)
		return 1
	}
	cred := os.Getenv("CREDENTIALS_DIRECTORY")
	path := os.Getenv("IDD_PROJECT_TOKEN_FILE")
	if path == "" && filepath.IsAbs(cred) {
		path = filepath.Join(cred, "project-token")
	}
	token, err := projectToken(path)
	if err != nil {
		e.Log("project-sync: %v", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err = project.Reconcile(ctx, c, project.New(token), &project.Local{State: e.State, Repos: repos}, e.Stdout, show); err != nil {
		e.Log("project-sync: %v", err)
		return 1
	}
	return 0
}

func projectToken(path string) (string, error) {
	fail := errors.New("dedicated Project credential missing or unreadable")
	if !filepath.IsAbs(path) {
		return "", fail
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fail
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return "", fail
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	token := strings.TrimSpace(string(data))
	if err != nil || len(data) > 4096 || len(token) == 0 || strings.ContainsAny(token, " \t\r\n") {
		return "", fail
	}
	return token, nil
}
