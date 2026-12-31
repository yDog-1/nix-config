package controller

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/github"
	"idd/internal/journal"
	"idd/internal/statedir"
)

const (
	manualCompletionRepo = "yDog-1/nix-config"
	stoppedIssue         = github.Number(104)
	queuedIssue          = github.Number(105)
	stoppedInitial       = "1 blocked no-associated-pr aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 123 123 - [] ordinary\n"
	completionReceipt    = "initial-normal-completion"

	manualRepoFields  = `"id":"synthetic-repo","nameWithOwner":"yDog-1/nix-config","owner":{"__typename":"User","id":"synthetic-owner","login":"yDog-1"},"defaultBranchRef":{"name":"main"}`
	manualIssueFields = `"id":"synthetic-issue-104","number":104,"state":"CLOSED","stateReason":"COMPLETED","closedAt":"2026-12-30T23:45:28Z"`
	manualCloseEvent  = `{"__typename":"ClosedEvent","id":"synthetic-close-104","createdAt":"2026-12-30T23:45:28Z","stateReason":"COMPLETED","closable":{"id":"synthetic-issue-104","number":104},"closer":{"__typename":"PullRequest","id":"synthetic-pr-114","number":114,"repository":{"id":"synthetic-repo","nameWithOwner":"yDog-1/nix-config"}}}`
	manualTimeline    = `{"data":{"repository":{` + manualRepoFields + `,"issue":{` + manualIssueFields + `,"timelineItems":{"totalCount":1,"pageInfo":{"hasNextPage":false,"endCursor":"close"},"nodes":[` + manualCloseEvent + `]}}}}}`
	manualPull        = `{"data":{"repository":{` + manualRepoFields + `,
"issue":{` + manualIssueFields + `,"timelineItems":{"totalCount":1,"nodes":[` + manualCloseEvent + `]},
"closedByPullRequestsReferences":{"totalCount":1,"pageInfo":{"hasNextPage":false,"endCursor":"linked"},"nodes":[
  {"id":"synthetic-pr-114","number":114,"state":"MERGED","repository":{"id":"synthetic-repo","nameWithOwner":"yDog-1/nix-config"}}]}},
"branchPRs":{"totalCount":0,"pageInfo":{"hasNextPage":false,"endCursor":null},"nodes":[]},
"pullRequest":{"id":"synthetic-pr-114","number":114,"state":"MERGED","merged":true,"mergedAt":"2026-12-30T23:45:27Z","author":{"__typename":"User","id":"synthetic-owner","login":"yDog-1"},
  "repository":{"id":"synthetic-repo","nameWithOwner":"yDog-1/nix-config"},"headRepository":{"id":"synthetic-repo","nameWithOwner":"yDog-1/nix-config"},
  "isCrossRepository":false,"headRefName":"refactor/idd-go","baseRefName":"main","mergeCommit":{"oid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
  "closingIssuesReferences":{"totalCount":1,"pageInfo":{"hasNextPage":false,"endCursor":"issue"},"nodes":[
    {"id":"synthetic-issue-104","number":104,"repository":{"id":"synthetic-repo","nameWithOwner":"yDog-1/nix-config"}}]}}}}}`
)

type manualCompletionFixture struct {
	engine  Engine
	job     string
	log     *bytes.Buffer
	history map[string]string
}

func newManualCompletionFixture(t *testing.T) manualCompletionFixture {
	t.Helper()
	root := t.TempDir()
	var logs bytes.Buffer
	e := Engine{State: filepath.Join(root, "state"), Runtime: filepath.Join(root, "runtime"), Repo: manualCompletionRepo, Stdout: io.Discard, Stderr: &logs}
	job := filepath.Join(e.State, "jobs", e.Repo, "issue-104")
	bin := filepath.Join(root, "bin")
	for _, dir := range []string{job, e.Runtime, bin} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"bash", "python3", "timeout"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	t.Setenv("HOME", root)
	t.Setenv("IDD_FIXTURE_ROOT", root)
	t.Setenv("IDD_FIXTURE_ISSUE_TERMINALS", `{"terminals":[]}`)
	t.Setenv("IDD_FIXTURE_PR_TERMINALS", `{"terminals":[]}`)
	t.Setenv("IDD_FIXTURE_INVENTORY", `[]`)
	t.Cleanup(func() {
		if raw, err := os.ReadFile(filepath.Join(root, "unexpected")); !os.IsNotExist(err) {
			t.Errorf("unexpected command attempt: %s (%v)", raw, err)
		}
	})
	bash := "#!" + filepath.Join(bin, "bash") + "\n"
	writeManualCompletionFile(t, filepath.Join(bin, "hc"), bash+`case "$*" in
'ls --json --label herdr.tab=yDog-1/nix-config/issue#104') printf '%s\n' "$IDD_FIXTURE_ISSUE_TERMINALS" ;;
'ls --json --label herdr.tab=yDog-1/nix-config/pr#114') printf '%s\n' "$IDD_FIXTURE_PR_TERMINALS" ;;
*) printf 'hc %s\n' "$*" >> "$IDD_FIXTURE_ROOT/unexpected"; exit 1 ;;
esac
`)
	writeManualCompletionFile(t, filepath.Join(bin, "gh"), bash+`case "$*" in
*mutation*) ;;
'api graphql -f query=query NormalCompletionTimeline('*' -f owner=yDog-1 -f name=nix-config -F number=104') printf '%s\n' "$(<"$IDD_FIXTURE_ROOT/timeline.json")"; exit ;;
'api graphql -f query=query NormalCompletionPull('*' -f owner=yDog-1 -f name=nix-config -F number=104 -F pull=114 -f head=issue-dev/issue-104') printf '%s\n' "$(<"$IDD_FIXTURE_ROOT/pull.json")"; exit ;;
esac
printf 'gh %s\n' "$*" >> "$IDD_FIXTURE_ROOT/unexpected"
exit 1
`)
	for _, name := range []string{"git", "ghq", "pi"} {
		writeManualCompletionFile(t, filepath.Join(bin, name), bash+`printf '%s %s\n' "$0" "$*" >> "$IDD_FIXTURE_ROOT/unexpected"; exit 1`)
	}
	writeManualCompletionFile(t, filepath.Join(root, "timeline.json"), manualTimeline)
	writeManualCompletionFile(t, filepath.Join(root, "pull.json"), manualPull)
	writeManualCompletionFile(t, filepath.Join(e.Runtime, "go-adapter.sh"), `case "${6-} ${7-}" in
'issue_snapshot 104') [[ -z ${IDD_FIXTURE_SNAPSHOT_FAILURE:-} ]] || exit 1; printf '%s\n' '{"owned":true,"open":false,"hasPR":false,"eligible":false,"stateReason":"COMPLETED","implementation":"none","closedImplementationPRs":[]}' ;;
'issue_snapshot 105') printf '%s\n' '{"owned":true,"open":true,"hasPR":false,"eligible":true,"implementation":"none","closedImplementationPRs":[]}' ;;
'issue_snapshot 106') printf '%s\n' '{"owned":true,"open":true,"hasPR":false,"eligible":false,"implementation":"none","closedImplementationPRs":[]}' ;;
'issue_comments 104'|'issue_comments 106') printf '%s\n' '[]' ;;
'initial-prs ') printf '%s\n' "$IDD_FIXTURE_INVENTORY" ;;
'owner_account ') printf '%s\n' yDog-1 ;;
*) printf 'adapter %s\n' "$*" >> "$IDD_FIXTURE_ROOT/unexpected"; exit 1 ;;
esac
`)
	// The Go-only package build does not include the production runtime. This
	// fixture accepts an empty repair inventory, not arbitrary repair state.
	writeManualCompletionFile(t, filepath.Join(e.Runtime, "repair-policy.py"), `import re
HASH = re.compile(r"[0-9a-f]{64}")
OID = re.compile(r"[0-9a-f]{40}")
def journals(job, pr):
    if any(job.glob(f"repair-{pr}-*.event")) or any(job.glob(f"repair-pass-{pr}-*.json")):
        raise ValueError("unexpected fixture repair state")
    return {}, []
`)
	writeManualCompletionFile(t, filepath.Join(e.State, "enabled"), "")
	history := map[string]string{
		filepath.Join(job, journal.InitialName()):                                 stoppedInitial,
		filepath.Join(job, "last.log"):                                            "worker stopped before opening a PR\n",
		filepath.Join(e.State, "worktrees", e.Repo, "issue-104", "preserved.txt"): "old worktree\n",
		filepath.Join(e.State, "sessions", e.Repo, "issue-104", "old.jsonl"):      `{"type":"session","id":"old-issue-worker"}` + "\n",
	}
	for path, value := range history {
		writeManualCompletionFile(t, path, value)
	}
	return manualCompletionFixture{engine: e, job: job, log: &logs, history: history}
}

func writeManualCompletionFile(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0700); err != nil {
		t.Fatal(err)
	}
}

func observeQueuedReservation(t *testing.T, e Engine) (github.Number, int) {
	t.Helper()
	lock, err := e.LockInitialRepo()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	return e.InitialSlot(t.Context(), queuedIssue, 0, false, 0)
}

func (f manualCompletionFixture) assertPreserved(t *testing.T) {
	t.Helper()
	for path, want := range f.history {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("historical %s = %q (%v), want %q", path, got, err, want)
		}
	}
	for _, path := range []string{
		filepath.Join(f.job, "initial-abandoned"),
		filepath.Join(filepath.Dir(f.job), "issue-105"),
	} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			detail, _ := os.ReadFile(path)
			t.Errorf("unexpected path %s (%v): %s", path, err, strings.TrimSpace(string(detail)))
		}
	}
}

func TestNormalCompletionReleasesQueuedReservation(t *testing.T) {
	f := newManualCompletionFixture(t)
	observedLock := filepath.Join(f.job, "repair-observed-114.lock")
	writeManualCompletionFile(t, observedLock, "")
	f.history[observedLock] = ""
	if plan, code := f.engine.PlanInitial(t.Context(), queuedIssue, 0); plan.Number != queuedIssue || code != 0 {
		t.Fatalf("fixture #105 must be eligible for initial planning, got issue #%d, status %d", plan.Number, code)
	}
	if blocker, code := observeQueuedReservation(t, f.engine); blocker != stoppedIssue || code != 1 {
		t.Fatalf("before reconciliation: #105 blocker #%d, status %d; want #104, reserved", blocker, code)
	}
	lockPath := filepath.Join(f.job, "lock")
	oldLock, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	code := f.engine.ReconcileInitial(t.Context())
	if newLock, err := os.Stat(lockPath); err != nil || !os.SameFile(oldLock, newLock) {
		t.Fatalf("reconciliation replaced the historical job lock: %v", err)
	}
	if blocker, code := observeQueuedReservation(t, f.engine); blocker != 0 || code != 0 {
		t.Fatalf("after reconciliation: #105 blocker #%d, status %d; want no blocker, available; log: %s", blocker, code, f.log)
	}
	if code != 0 {
		t.Fatalf("reconciliation returned %d; log: %s", code, f.log)
	}
	f.assertPreserved(t)
	receipt := filepath.Join(f.job, completionReceipt)
	before, err := os.Stat(receipt)
	if err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if code := f.engine.ReconcileInitial(t.Context()); code != 0 {
		t.Fatalf("repeated reconciliation returned %d; log: %s", code, f.log)
	}
	after, err := os.Stat(receipt)
	if err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(receipt)
	if err != nil || !bytes.Equal(first, second) || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("repeated reconciliation rewrote its receipt: %v", err)
	}
	if blocker, code := observeQueuedReservation(t, f.engine); blocker != 0 || code != 0 {
		t.Fatalf("after repeated reconciliation: #105 blocker #%d, status %d; want no blocker, available", blocker, code)
	}
	f.assertPreserved(t)

	// A receipt is evidence about one exact historical journal, not a
	// permanent bypass for later or concurrently changed state.
	writeManualCompletionFile(t, filepath.Join(f.job, journal.InitialName()), strings.Replace(stoppedInitial, " 123 -", " 124 -", 1))
	if blocker, code := observeQueuedReservation(t, f.engine); code == 0 {
		t.Fatalf("a receipt for a different journal released #105: blocker #%d", blocker)
	}
	writeManualCompletionFile(t, filepath.Join(f.job, journal.InitialName()), "1 complete - - - 123 - [] ordinary\n")
	if blocker, code := observeQueuedReservation(t, f.engine); code == 0 {
		t.Fatalf("a conflicting managed completion journal released #105: blocker #%d", blocker)
	}
}

func TestNormalCompletionKeepsUnsettledReservation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, manualCompletionFixture) func()
	}{
		{"issue lock held", func(t *testing.T, f manualCompletionFixture) func() {
			return holdCompletionLock(t, f.job, "lock")
		}},
		{"PR execution lock held", func(t *testing.T, f manualCompletionFixture) func() {
			return holdCompletionLock(t, filepath.Join(filepath.Dir(f.job), "pr-114"), "lock")
		}},
		{"live issue terminal", func(t *testing.T, f manualCompletionFixture) func() {
			t.Setenv("IDD_FIXTURE_ISSUE_TERMINALS", `{"terminals":[{"id":"old-issue-worker"}]}`)
			return nil
		}},
		{"unverified PR terminals", func(t *testing.T, f manualCompletionFixture) func() {
			t.Setenv("IDD_FIXTURE_PR_TERMINALS", `{}`)
			return nil
		}},
		{"mismatched initial start receipt", func(t *testing.T, f manualCompletionFixture) func() {
			path := filepath.Join(f.job, "initial-start")
			f.history[path] = strings.TrimSuffix(journal.InitialName(), ".event") + " 2 -\n"
			writeManualCompletionFile(t, path, f.history[path])
			return nil
		}},
		{"pending managed completion receipt", func(t *testing.T, f manualCompletionFixture) func() {
			path := filepath.Join(f.job, "initial-completion-pending")
			f.history[path] = ""
			writeManualCompletionFile(t, path, f.history[path])
			return nil
		}},
		{"unsettled PR review receipt", func(t *testing.T, f manualCompletionFixture) func() {
			path := filepath.Join(filepath.Dir(f.job), "pr-114", "review-result.pending")
			f.history[path] = "unsettled review result\n"
			writeManualCompletionFile(t, path, f.history[path])
			return nil
		}},
		{"competing initial journal", func(t *testing.T, f manualCompletionFixture) func() {
			path := filepath.Join(filepath.Dir(f.job), "issue-106", journal.InitialName())
			f.history[path] = stoppedInitial
			writeManualCompletionFile(t, path, f.history[path])
			return nil
		}},
		{"unconfirmed issue worker exit", func(t *testing.T, f manualCompletionFixture) func() {
			path := filepath.Join(f.job, journal.InitialName())
			f.history[path] = "1 started\n"
			writeManualCompletionFile(t, path, f.history[path])
			return nil
		}},
		{"competing open implementation", func(t *testing.T, f manualCompletionFixture) func() {
			t.Setenv("IDD_FIXTURE_INVENTORY", `[116]`)
			return nil
		}},
		{"incomplete open inventory", func(t *testing.T, f manualCompletionFixture) func() {
			t.Setenv("IDD_FIXTURE_INVENTORY", `null`)
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newManualCompletionFixture(t)
			release := tc.setup(t, f)
			f.engine.ReconcileInitial(t.Context())
			if release != nil {
				release()
			}
			if blocker, code := observeQueuedReservation(t, f.engine); blocker != stoppedIssue || code != 1 {
				t.Fatalf("#105 blocker #%d, status %d; want #104, reserved; log: %s", blocker, code, f.log)
			}
			if _, err := os.Lstat(filepath.Join(f.job, completionReceipt)); !os.IsNotExist(err) {
				t.Fatalf("unsettled work produced a completion receipt: %v", err)
			}
			f.assertPreserved(t)
		})
	}
}

func TestUnverifiedNormalCompletionDefersWithoutFailingReconciliation(t *testing.T) {
	f := newManualCompletionFixture(t)
	writeManualCompletionFile(t, filepath.Join(filepath.Dir(f.engine.State), "timeline.json"), `{}`)
	code := f.engine.ReconcileInitial(t.Context())
	if code != 0 || !strings.Contains(f.log.String(), "repository, owner or default-branch identity could not be verified") {
		t.Fatalf("normal completion should defer without failing reconciliation: status %d, log: %s", code, f.log)
	}
	if blocker, code := observeQueuedReservation(t, f.engine); blocker != stoppedIssue || code != 1 {
		t.Fatalf("missing evidence released the stopped reservation: blocker #%d, status %d", blocker, code)
	}
	if _, err := os.Lstat(filepath.Join(f.job, completionReceipt)); !os.IsNotExist(err) {
		t.Fatalf("missing evidence produced a completion record: %v", err)
	}
	f.assertPreserved(t)
}

func TestNormalCompletionProtectsJournalDuringSnapshotOutage(t *testing.T) {
	f := newManualCompletionFixture(t)
	path := filepath.Join(f.job, journal.InitialName())
	f.history[path] = strings.Replace(stoppedInitial, " 123 123 -", " - 0 -", 1)
	writeManualCompletionFile(t, path, f.history[path])
	if code := f.engine.ReconcileInitial(t.Context()); code != 0 {
		t.Fatalf("reconciliation returned %d; log: %s", code, f.log)
	}
	t.Setenv("IDD_FIXTURE_SNAPSHOT_FAILURE", "1")
	if code := f.engine.ReconcileInitial(t.Context()); code != 1 {
		t.Fatalf("unavailable snapshot returned %d; log: %s", code, f.log)
	}
	f.assertPreserved(t)
	if blocker, code := observeQueuedReservation(t, f.engine); blocker != 0 || code != 0 {
		t.Fatalf("independently verified completion no longer matches the journal: blocker #%d, status %d", blocker, code)
	}
}

func TestCompletedIssueWithoutProofStillBlocksExplicitRetry(t *testing.T) {
	f := newManualCompletionFixture(t)
	path := filepath.Join(f.job, journal.InitialName())
	writeManualCompletionFile(t, path, strings.Replace(stoppedInitial, " [] ordinary", " - ordinary", 1))
	lock, err := f.engine.LockInitialRepo()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if blocker, code := f.engine.InitialSlot(t.Context(), queuedIssue, 0, true, 0); blocker != stoppedIssue || code != 1 {
		t.Fatalf("explicit retry bypassed a completed Issue with no evidence record: blocker #%d, status %d", blocker, code)
	}
}

func holdCompletionLock(t *testing.T, dir, name string) func() {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := statedir.TryLock(dir, name)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
