package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"idd/internal/command"
	"idd/internal/github"
)

type CheckoutRole string
type SnapshotKind string

const (
	IssueRole     CheckoutRole = "issue"
	PRRole        CheckoutRole = "pr"
	IssueSnapshot SnapshotKind = "issue"
	PRSnapshot    SnapshotKind = "pr"
)

type CheckoutRequest struct {
	Role                         CheckoutRole
	Kind                         SnapshotKind
	ID                           github.Number // job identity; for a repair this is the Issue, not the PR
	Number                       github.Number // snapshot identity
	Base, Head, HeadRef, BaseOID string
	Record                       string // absolute event record path; caller holds job lock
}

type FetchedTree struct {
	Request                         CheckoutRequest
	Clone, Common, Target, BaseHead string
	proof                           *treeProof
}

type treeProof struct {
	state, repo                     string
	request                         CheckoutRequest
	clone, common, target, baseHead string
}

func (e Engine) verifyFetched(ctx context.Context, f FetchedTree) error {
	p := f.proof
	if p == nil || p.state != e.State || p.repo != e.Repo || p.request != f.Request || p.clone != f.Clone || p.common != f.Common || p.target != f.Target || p.baseHead != f.BaseHead {
		return errors.New("unverified fetched tree")
	}
	common, err := git(ctx, f.Clone, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || common != f.Common {
		return errors.New("clone identity mismatch")
	}
	return nil
}

type MovedRefError struct{ Ref, Expected, Actual string }

func (e *MovedRefError) Error() string {
	return fmt.Sprintf("ref %s moved: expected %s, got %s", e.Ref, e.Expected, e.Actual)
}

var ErrStaleInitial = errors.New("unstarted initial checkout cannot safely include base")
var oidPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func git(ctx context.Context, dir string, args ...string) (string, error) {
	a := append([]string{"-c", "core.hooksPath=/dev/null", "-C", dir}, args...)
	out, err := command.CaptureDiagnostics(ctx, "git", a...)
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}
func (e Engine) paths(r CheckoutRequest) (job, tree, branch string) {
	name := string(r.Role) + "-" + r.ID.String()
	return filepath.Join(e.State, "jobs", e.Repo, name), filepath.Join(e.State, "worktrees", e.Repo, name), "issue-dev/issue-" + r.ID.String()
}
func (e Engine) validate(r CheckoutRequest) error {
	if !github.ValidRepo(e.Repo) || !r.ID.Valid() || !r.Number.Valid() || (r.Role != IssueRole && r.Role != PRRole) || (r.Kind != IssueSnapshot && r.Kind != PRSnapshot) || (r.Kind == IssueSnapshot && (r.Role != IssueRole || r.ID != r.Number)) || (r.Role == PRRole && r.ID != r.Number) {
		return errors.New("invalid checkout identity")
	}
	job, _, branch := e.paths(r)
	if !filepath.IsAbs(e.State) || !filepath.IsAbs(r.Record) || filepath.Dir(r.Record) != job {
		return errors.New("invalid state or record path")
	}
	if r.Kind == PRSnapshot && (!oidPattern.MatchString(r.Head) || !oidPattern.MatchString(r.BaseOID) || (r.Role == IssueRole && r.HeadRef != branch)) {
		return errors.New("invalid PR snapshot")
	}
	return nil
}

// FetchTreeRefs and PrepareTree are deliberately separate: review preparation
// occurs after attempt journaling. The caller must hold the job lock throughout.
func (e Engine) FetchTreeRefs(ctx context.Context, r CheckoutRequest) (FetchedTree, error) {
	if err := e.validate(r); err != nil {
		return FetchedTree{}, err
	}
	root, err := command.Run(ctx, "ghq", "root")
	if err != nil {
		return FetchedTree{}, err
	}
	clone := filepath.Join(root, "github.com", e.Repo)
	url := "https://github.com/" + e.Repo + ".git"
	origin, err := git(ctx, clone, "config", "--get", "remote.origin.url")
	if err != nil {
		return FetchedTree{}, err
	}
	short := strings.TrimSuffix(url, ".git")
	ssh := "git@github.com:" + e.Repo
	sshURL := "ssh://git@github.com/" + e.Repo
	if origin != url && origin != short && origin != ssh && origin != ssh+".git" && origin != sshURL && origin != sshURL+".git" {
		return FetchedTree{}, errors.New("unexpected origin")
	}
	return e.fetch(ctx, r, clone, url)
}

// fetch is separate so tests can use only a local repository and remote.
func (e Engine) fetch(ctx context.Context, r CheckoutRequest, clone, url string) (FetchedTree, error) {
	if err := e.validate(r); err != nil {
		return FetchedTree{}, err
	}
	common, err := git(ctx, clone, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return FetchedTree{}, err
	}
	ref := r.Base
	if r.Kind == PRSnapshot {
		ref = r.HeadRef
	}
	for _, name := range []string{ref, r.Base} {
		if _, err := git(ctx, clone, "check-ref-format", "refs/heads/"+name); err != nil {
			return FetchedTree{}, err
		}
	}
	fetched := "refs/issue-dev/fetched/" + string(r.Role) + "-" + r.ID.String()
	if r.Kind == PRSnapshot && r.Role == IssueRole {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
	}
	_, err = git(ctx, clone, "fetch", "--no-tags", "--no-write-fetch-head", url, "+refs/heads/"+ref+":"+fetched+"/head", "+refs/heads/"+r.Base+":"+fetched+"/base")
	if err != nil {
		return FetchedTree{}, err
	}
	target, err := git(ctx, clone, "rev-parse", fetched+"/head^{commit}")
	if err != nil {
		return FetchedTree{}, err
	}
	base, err := git(ctx, clone, "rev-parse", fetched+"/base^{commit}")
	if err != nil {
		return FetchedTree{}, err
	}
	if r.Kind == PRSnapshot && r.BaseOID != base {
		return FetchedTree{}, &MovedRefError{r.Base, r.BaseOID, base}
	}
	if r.Kind == PRSnapshot && r.Head != target {
		return FetchedTree{}, &MovedRefError{ref, r.Head, target}
	}
	return FetchedTree{Request: r, Clone: clone, Common: common, Target: target, BaseHead: base,
		proof: &treeProof{e.State, e.Repo, r, clone, common, target, base}}, nil
}

func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
func regular(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
func clean(ctx context.Context, tree string) bool {
	out, err := git(ctx, tree, "status", "--porcelain", "--untracked-files=all", "--ignored")
	return err == nil && out == ""
}
func ancestor(ctx context.Context, tree, a, b string) bool {
	_, err := git(ctx, tree, "merge-base", "--is-ancestor", a, b)
	return err == nil
}
func owned(ctx context.Context, job, tree, common string) error {
	info, err := os.Lstat(tree)
	if err != nil || !info.IsDir() || !regular(filepath.Join(job, "owned")) {
		return errors.New("worktree is not owned")
	}
	top, err := git(ctx, tree, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	shared, err := git(ctx, tree, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	if top != tree || shared != common {
		return errors.New("worktree identity mismatch")
	}
	return nil
}

func (e Engine) PrepareTree(ctx context.Context, f FetchedTree) (string, error) {
	r := f.Request
	if err := e.validate(r); err != nil {
		return "", err
	}
	if err := e.verifyFetched(ctx, f); err != nil {
		return "", err
	}
	job, tree, branch := e.paths(r)
	present, err := exists(tree)
	if err != nil {
		return "", err
	}
	if !regular(filepath.Join(job, "owned")) {
		if present {
			return "", errors.New("refusing to adopt worktree")
		}
		if r.Role == IssueRole {
			if _, err := git(ctx, f.Clone, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
				return "", errors.New("refusing to adopt branch")
			}
		}
		file, err := os.OpenFile(filepath.Join(job, "owned"), os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			return "", err
		}
		if err = file.Close(); err != nil {
			return "", err
		}
	}
	if !present {
		if err := os.MkdirAll(filepath.Dir(tree), 0700); err != nil {
			return "", err
		}
		var args []string
		if r.Role == PRRole {
			args = []string{"worktree", "add", "--detach", tree, f.Target}
		} else if _, err := git(ctx, f.Clone, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
			args = []string{"worktree", "add", tree, branch}
		} else {
			args = []string{"worktree", "add", "-b", branch, tree, f.Target}
		}
		if _, err := git(ctx, f.Clone, args...); err != nil {
			return "", err
		}
	}
	if err := owned(ctx, job, tree, f.Common); err != nil {
		return "", err
	}
	head, err := git(ctx, tree, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if r.Role == PRRole {
		current, err := git(ctx, tree, "branch", "--show-current")
		if err != nil || current != "" {
			return "", errors.New("review worktree is not detached")
		}
		if !clean(ctx, tree) {
			return "", errors.New("review worktree is not clean")
		}
		if head != f.Target {
			if _, err := git(ctx, tree, "switch", "--detach", f.Target); err != nil {
				return "", err
			}
		}
		if !clean(ctx, tree) {
			return "", errors.New("review worktree is not clean")
		}
	} else {
		current, err := git(ctx, tree, "symbolic-ref", "--short", "HEAD")
		if err != nil || current != branch {
			return "", errors.New("implementation branch mismatch")
		}
		if r.Kind == PRSnapshot && !ancestor(ctx, tree, f.Target, head) {
			if !clean(ctx, tree) {
				return "", errors.New("implementation worktree is not clean")
			}
			if _, err := git(ctx, tree, "merge", "--ff-only", f.Target); err != nil {
				return "", err
			}
		} else if r.Kind == IssueSnapshot {
			recorded, err := exists(r.Record)
			if err != nil {
				return "", err
			}
			if !recorded && !ancestor(ctx, tree, f.Target, head) {
				if !clean(ctx, tree) || !ancestor(ctx, tree, head, f.Target) {
					return "", ErrStaleInitial
				}
				if _, err := git(ctx, tree, "merge", "--ff-only", f.Target); err != nil {
					return "", ErrStaleInitial
				}
			}
		}
	}
	return tree, nil
}

// CleanupTree removes only a clean, owned checkout whose HEAD is contained in
// mergedHead. It takes the job lock non-blockingly; false means preserved.
// Callers must independently verify the merged PR and abandonment policy.
func (e Engine) CleanupTree(ctx context.Context, f FetchedTree, mergedHead string) (bool, error) {
	r := f.Request
	if err := e.validate(r); err != nil {
		return false, err
	}
	if err := e.verifyFetched(ctx, f); err != nil {
		return false, err
	}
	if !oidPattern.MatchString(mergedHead) {
		return false, errors.New("invalid merged head")
	}
	return e.cleanupOne(ctx, r.Role, r.ID, f.Clone, f.Common, mergedHead)
}

func (e Engine) cleanupOne(ctx context.Context, role CheckoutRole, id github.Number, clone, common, mergedHead string) (bool, error) {
	r := CheckoutRequest{Role: role, ID: id}
	job, tree, _ := e.paths(r)
	if r.Role == IssueRole {
		abandoned, err := exists(filepath.Join(job, "initial-abandoned"))
		if err != nil {
			return false, err
		}
		if abandoned {
			return false, nil
		}
	}
	present, err := exists(tree)
	if err != nil {
		return false, err
	}
	if !present || !regular(filepath.Join(job, "owned")) {
		return false, nil
	}
	lock, err := os.OpenFile(filepath.Join(job, "lock"), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, nil
		}
		return false, err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if r.Role == IssueRole {
		abandoned, err := exists(filepath.Join(job, "initial-abandoned"))
		if err != nil {
			return false, err
		}
		if abandoned {
			return false, nil
		}
	}
	if err := owned(ctx, job, tree, common); err != nil {
		return false, err
	}
	head, err := git(ctx, tree, "rev-parse", "HEAD")
	if err != nil {
		return false, err
	}
	if !clean(ctx, tree) || !ancestor(ctx, tree, head, mergedHead) {
		return false, nil
	}
	if _, err := git(ctx, clone, "worktree", "remove", tree); err != nil {
		return false, err
	}
	return true, nil
}

// worktreeDeps keeps the production GitHub boundary separate from local Git
// tests. It is deliberately private: callers cannot redirect cleanup.
type worktreeDeps struct {
	legacy    func(context.Context, string, string, ...string) (string, error)
	clone     func(context.Context) (string, error)
	fetchPull func(context.Context, string, github.Number) error
}

func (e Engine) worktreeDeps() worktreeDeps {
	return worktreeDeps{
		legacy: e.Legacy,
		clone:  e.launchClone,
		fetchPull: func(ctx context.Context, clone string, n github.Number) error {
			_, err := git(ctx, clone, "fetch", "--no-tags", "--no-write-fetch-head", "https://github.com/"+e.Repo+".git", "refs/pull/"+n.String()+"/head")
			return err
		},
	}
}

type mergedSnapshot struct {
	Number  github.Number  `json:"number"`
	Trusted bool           `json:"trusted"`
	State   string         `json:"state"`
	Issue   *github.Number `json:"issue"`
	HeadRef string         `json:"headRef"`
	Head    string         `json:"head"`
}

func canonicalNumber(s string) github.Number {
	n, err := strconv.ParseInt(s, 10, 64)
	value := github.Number(n)
	if err != nil || !value.Valid() || value.String() != s {
		return 0
	}
	return value
}

// CleanupMerged re-reads and validates the PR through the reference snapshot
// adapter. It never accepts a caller-supplied snapshot or checkout identity.
func (e Engine) CleanupMerged(ctx context.Context, number github.Number) error {
	return e.cleanupMergedNumber(ctx, number, e.worktreeDeps())
}

func (e Engine) cleanupMergedNumber(ctx context.Context, number github.Number, d worktreeDeps) error {
	if !github.ValidRepo(e.Repo) || !filepath.IsAbs(e.State) || !number.Valid() {
		return errors.New("invalid cleanup identity")
	}
	raw, err := d.legacy(ctx, "", "pr_snapshot", number.String())
	if err != nil {
		return err
	}
	return e.cleanupMergedObserved(ctx, number, raw, d)
}

func (e Engine) cleanupMergedObserved(ctx context.Context, number github.Number, raw string, d worktreeDeps) error {
	var snap mergedSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return fmt.Errorf("invalid PR snapshot: %w", err)
	}
	if snap.Number != number {
		return errors.New("PR snapshot identity mismatch")
	}
	if !snap.Trusted || snap.State != "MERGED" {
		return nil
	}
	return e.cleanupMerged(ctx, snap, d)
}

func (e Engine) prHasAbandonedInitial(s mergedSnapshot) (bool, error) {
	ref, ok := strings.CutPrefix(s.HeadRef, "issue-dev/issue-")
	if !ok {
		return false, nil
	}
	id := canonicalNumber(ref)
	if !id.Valid() {
		return false, nil
	}
	marker := filepath.Join(e.State, "jobs", e.Repo, "issue-"+id.String(), "initial-abandoned")
	present, err := exists(marker)
	if err != nil || !present {
		return false, err
	}
	if s.Issue != nil && *s.Issue == id {
		return true, nil
	}
	// The shell's jq check treats an unreadable or malformed marker as no match.
	raw, err := os.ReadFile(marker)
	if err != nil {
		return false, nil
	}
	var record struct {
		Target struct {
			Implementations []struct {
				Number github.Number `json:"number"`
			} `json:"implementations"`
		} `json:"target"`
	}
	if json.Unmarshal(raw, &record) != nil {
		return false, nil
	}
	for _, pr := range record.Target.Implementations {
		if pr.Number == s.Number {
			return true, nil
		}
	}
	return false, nil
}

func (e Engine) cleanupMerged(ctx context.Context, s mergedSnapshot, d worktreeDeps) error {
	abandoned, err := e.prHasAbandonedInitial(s)
	if err != nil || abandoned {
		return err
	}
	if !oidPattern.MatchString(s.Head) {
		return errors.New("invalid merged head")
	}
	clone, err := d.clone(ctx)
	if err != nil {
		return err
	}
	common, err := git(ctx, clone, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	if _, err := git(ctx, clone, "cat-file", "-e", s.Head+"^{commit}"); err != nil {
		if err := d.fetchPull(ctx, clone, s.Number); err != nil {
			return err
		}
		if _, err := git(ctx, clone, "cat-file", "-e", s.Head+"^{commit}"); err != nil {
			return fmt.Errorf("merged head unavailable after fetch: %w", err)
		}
	}
	if _, err := e.cleanupOne(ctx, PRRole, s.Number, clone, common, s.Head); err != nil {
		return err
	}
	if s.Issue != nil && s.Issue.Valid() {
		_, err = e.cleanupOne(ctx, IssueRole, *s.Issue, clone, common, s.Head)
	}
	return err
}

// Reap finds managed worktrees and rechecks their merged PR snapshots. Errors
// from one candidate do not prevent the other candidates from being examined.
func (e Engine) Reap(ctx context.Context) error { return e.reap(ctx, e.worktreeDeps()) }

func (e Engine) reap(ctx context.Context, d worktreeDeps) error {
	if !github.ValidRepo(e.Repo) || !filepath.IsAbs(e.State) {
		return errors.New("invalid reap identity")
	}
	entries, err := os.ReadDir(filepath.Join(e.State, "worktrees", e.Repo))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		name := entry.Name()
		role, idText, ok := strings.Cut(name, "-")
		id := canonicalNumber(idText)
		if !ok || !id.Valid() || (role != "issue" && role != "pr") {
			continue
		}
		number := id
		if role == "issue" {
			result, err := d.legacy(ctx, "", "merged_pr_for_issue", id.String())
			if err != nil {
				failures = append(failures, fmt.Errorf("issue %s: %w", id, err))
				continue
			}
			if result == "" || result == `""` {
				continue
			}
			number = canonicalNumber(strings.TrimSpace(result))
			if !number.Valid() {
				failures = append(failures, fmt.Errorf("issue %s: invalid merged PR", id))
				continue
			}
		}
		if err := e.cleanupMergedNumber(ctx, number, d); err != nil {
			failures = append(failures, fmt.Errorf("PR %s: %w", number, err))
		}
	}
	return errors.Join(failures...)
}
