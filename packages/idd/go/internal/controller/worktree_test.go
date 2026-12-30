package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"idd/internal/github"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir}, args...)...)
	c.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
func fixture(t *testing.T) (Engine, CheckoutRequest, string, string) {
	t.Helper()
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	if out, err := exec.Command("git", "init", "--bare", remote).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	source := filepath.Join(root, "source")
	if out, err := exec.Command("git", "clone", remote, source).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	runGit(t, source, "config", "user.email", "test@example.invalid")
	runGit(t, source, "config", "user.name", "Test")
	runGit(t, source, "switch", "-c", "main")
	if err := os.WriteFile(filepath.Join(source, "a"), []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, source, "add", "a")
	runGit(t, source, "commit", "-m", "initial")
	runGit(t, source, "push", "origin", "main")
	clone := filepath.Join(root, "clone")
	if out, err := exec.Command("git", "clone", "--no-checkout", remote, clone).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	e := Engine{State: filepath.Join(root, "state"), Repo: "yDog-1/test"}
	r := CheckoutRequest{Role: IssueRole, Kind: IssueSnapshot, ID: 1, Number: 1, Base: "main"}
	job, _, _ := e.paths(r)
	if err := os.MkdirAll(job, 0700); err != nil {
		t.Fatal(err)
	}
	r.Record = filepath.Join(job, "initial.event")
	return e, r, clone, source
}
func TestInitialPreflightPreservesDirtyStaleWork(t *testing.T) {
	e, r, clone, src := fixture(t)
	ctx := context.Background()
	remote := filepath.Join(filepath.Dir(src), "remote.git")
	f, err := e.fetch(ctx, r, clone, remote)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := e.PrepareTree(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "dirty"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a"), []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, src, "commit", "-am", "second")
	runGit(t, src, "push", "origin", "main")
	f, err = e.fetch(ctx, r, clone, remote)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.PrepareTree(ctx, f)
	if !errors.Is(err, ErrStaleInitial) {
		t.Fatalf("expected stale initial, got %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(tree, "dirty")); err != nil || string(b) != "keep" {
		t.Fatal("dirty work lost", err)
	}
}
func TestReviewFetchAndDeferredPrepare(t *testing.T) {
	e, r, clone, src := fixture(t)
	ctx := context.Background()
	remote := filepath.Join(filepath.Dir(src), "remote.git")
	oid := runGit(t, src, "rev-parse", "HEAD")
	runGit(t, src, "push", "origin", "HEAD:refs/heads/topic")
	r.Role = PRRole
	r.Kind = PRSnapshot
	r.ID = 2
	r.Number = 2
	r.Head = oid
	r.BaseOID = oid
	r.HeadRef = "topic"
	job, tree, _ := e.paths(r)
	if err := os.MkdirAll(job, 0700); err != nil {
		t.Fatal(err)
	}
	r.Record = filepath.Join(job, "review.event")
	f, err := e.fetch(ctx, r, clone, remote)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("fetch prepared a worktree")
	}
	if f.Target != oid || f.BaseHead != oid {
		t.Fatal("wrong fetched revisions")
	}
	if _, err := e.PrepareTree(ctx, f); err != nil {
		t.Fatal(err)
	}
	if got := runGit(t, tree, "branch", "--show-current"); got != "" {
		t.Fatal("review not detached", got)
	}
	r.Head = strings.Repeat("a", 40)
	_, err = e.fetch(ctx, r, clone, remote)
	var moved *MovedRefError
	if !errors.As(err, &moved) || moved.Ref != "topic" {
		t.Fatalf("expected moved head, got %v", err)
	}
}
func TestRepairRequiresIssueHeadRef(t *testing.T) {
	e, r, _, _ := fixture(t)
	r.Kind = PRSnapshot
	r.Number = 2
	r.Head = strings.Repeat("a", 40)
	r.BaseOID = r.Head
	r.HeadRef = "topic"
	if err := e.validate(r); err == nil {
		t.Fatal("accepted wrong repair branch")
	}
	r.HeadRef = "issue-dev/issue-1"
	if err := e.validate(r); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupPreservesDirtyAndAbandoned(t *testing.T) {
	e, r, clone, src := fixture(t)
	ctx := context.Background()
	remote := filepath.Join(filepath.Dir(src), "remote.git")
	f, err := e.fetch(ctx, r, clone, remote)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := e.PrepareTree(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	dirty := filepath.Join(tree, "untracked")
	if err := os.WriteFile(dirty, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	removed, err := e.CleanupTree(ctx, f, f.Target)
	if err != nil || removed {
		t.Fatalf("dirty cleanup: %v %v", removed, err)
	}
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	job, _, _ := e.paths(r)
	marker := filepath.Join(job, "initial-abandoned")
	if err := os.Symlink("missing", marker); err != nil {
		t.Fatal(err)
	}
	removed, err = e.CleanupTree(ctx, f, f.Target)
	if err != nil || removed {
		t.Fatalf("abandoned cleanup: %v %v", removed, err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	removed, err = e.CleanupTree(ctx, f, f.Target)
	if err != nil || !removed {
		t.Fatalf("clean cleanup: %v %v", removed, err)
	}
	if _, err := os.Lstat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("worktree still exists")
	}
}

func TestCleanupLockIgnoredAndDivergence(t *testing.T) {
	e, r, clone, src := fixture(t)
	ctx := context.Background()
	f, err := e.fetch(ctx, r, clone, filepath.Join(filepath.Dir(src), "remote.git"))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := e.PrepareTree(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	job, _, _ := e.paths(r)
	lock, err := os.OpenFile(filepath.Join(job, "lock"), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	removed, err := e.CleanupTree(ctx, f, f.Target)
	if err != nil || removed {
		t.Fatalf("locked: %v %v", removed, err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, ".gitignore"), []byte("ignored\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, tree, "add", ".gitignore")
	runGit(t, tree, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "local")
	head := runGit(t, tree, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(tree, "ignored"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	removed, err = e.CleanupTree(ctx, f, head)
	if err != nil || removed {
		t.Fatalf("ignored: %v %v", removed, err)
	}
	if err := os.Remove(filepath.Join(tree, "ignored")); err != nil {
		t.Fatal(err)
	}
	removed, err = e.CleanupTree(ctx, f, f.Target)
	if err != nil || removed {
		t.Fatalf("divergent: %v %v", removed, err)
	}
	removed, err = e.CleanupTree(ctx, f, head)
	if err != nil || !removed {
		t.Fatalf("clean: %v %v", removed, err)
	}
	removed, err = e.CleanupTree(ctx, f, head)
	if err != nil || removed {
		t.Fatalf("repeat: %v %v", removed, err)
	}
}

func TestFetchedTreeCannotBeForgedOrRedirected(t *testing.T) {
	e, r, clone, src := fixture(t)
	ctx := context.Background()
	f, err := e.fetch(ctx, r, clone, filepath.Join(filepath.Dir(src), "remote.git"))
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []FetchedTree{
		{Request: r, Clone: clone, Common: f.Common, Target: f.Target, BaseHead: f.BaseHead},
		func() FetchedTree { x := f; x.Clone = src; return x }(),
		func() FetchedTree { x := f; x.Common = src; return x }(),
		func() FetchedTree { x := f; x.Target = strings.Repeat("a", 40); return x }(),
	} {
		if _, err := e.PrepareTree(ctx, bad); err == nil {
			t.Fatal("accepted forged prepare")
		}
		if _, err := e.CleanupTree(ctx, bad, f.Target); err == nil {
			t.Fatal("accepted forged cleanup")
		}
	}
	_, tree, _ := e.paths(r)
	if _, err := os.Lstat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("forged prepare created worktree")
	}
}

func TestPublicFetchIsOffline(t *testing.T) {
	e, r, clone, _ := fixture(t)
	root := t.TempDir()
	repoDir := filepath.Join(root, "github.com", "yDog-1")
	if err := os.MkdirAll(repoDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(clone, filepath.Join(repoDir, "test")); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ghq"), []byte("#!/bin/sh\nprintf '%s\\n' "+"'"+root+"'"+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	runGit(t, clone, "remote", "set-url", "origin", "https://github.com/"+e.Repo+".git")
	if _, err := e.FetchTreeRefs(context.Background(), r); err == nil || !strings.Contains(err.Error(), "git fetch") {
		t.Fatalf("expected offline fetch failure, got %v", err)
	}
}

func TestReapRemovesMergedWorktree(t *testing.T) {
	e, r, clone, src := fixture(t)
	ctx := context.Background()
	f, err := e.fetch(ctx, r, clone, filepath.Join(filepath.Dir(src), "remote.git"))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := e.PrepareTree(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	d := worktreeDeps{
		legacy: func(_ context.Context, _ string, op string, args ...string) (string, error) {
			if op == "merged_pr_for_issue" {
				return "7", nil
			}
			return fmt.Sprintf(`{"number":7,"trusted":true,"state":"MERGED","issue":1,"headRef":"issue-dev/issue-1","head":%q}`, f.Target), nil
		},
		clone:     func(context.Context) (string, error) { return clone, nil },
		fetchPull: func(context.Context, string, github.Number) error { t.Fatal("unexpected fetch"); return nil },
	}
	if err := e.reap(ctx, d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("merged worktree remains: %v", err)
	}
	if err := e.reap(ctx, d); err != nil {
		t.Fatal(err)
	}
}
