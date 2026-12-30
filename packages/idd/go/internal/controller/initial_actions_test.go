package controller

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/journal"
)

func initialTestEngine(t *testing.T) (Engine, string) {
	t.Helper()
	root := t.TempDir()
	state := filepath.Join(root, "state")
	runtime := filepath.Join(root, "runtime")
	job := filepath.Join(state, "jobs", "yDog-1/repo", "issue-7")
	for _, dir := range []string{job, runtime} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "enabled"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	adapter := `#!/bin/bash
set -eu
runtime=$1; op=$6; shift 6
case "$op" in
 issue_snapshot) printf '%s' '{"owned":true,"open":true,"hasPR":false,"eligible":true,"implementation":"none","closedImplementationPRs":[]}' ;;
 issue_comments) if [[ -f $runtime/comments ]]; then printf '%s' "$(<"$runtime/comments")"; else printf '%s' '[]'; fi ;;
 post_issue_comment) printf '%s' "$2" > "$runtime/post" ;;
 update_issue_comment) printf '%s' "$2" > "$runtime/post" ;;
 *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(runtime, "go-adapter.sh"), []byte(adapter), 0600); err != nil {
		t.Fatal(err)
	}
	return Engine{State: state, Runtime: runtime, Repo: "yDog-1/repo", Stderr: io.Discard}, job
}
func putInitial(t *testing.T, dir string, r journal.Initial) {
	t.Helper()
	job, err := journal.OpenLockedJob(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer job.Close()
	if err := WriteInitial(job, r); err != nil {
		t.Fatal(err)
	}
}
func getInitial(t *testing.T, dir string) journal.Initial {
	t.Helper()
	job, err := journal.OpenLockedJob(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer job.Close()
	r, err := job.ReadInitial()
	if err != nil {
		t.Fatal(err)
	}
	return r.Initial
}
func TestRetryInitialRearmsWithBaseline(t *testing.T) {
	e, dir := initialTestEngine(t)
	putInitial(t, dir, journal.Initial{Attempts: 1, State: journal.Blocked, Reason: journal.NoAssociatedPR, Nonce: strings.Repeat("a", 32), Cursor: "45", Retry: journal.Ordinary})
	if rc := e.RetryInitial(context.Background(), 7); rc != 0 {
		t.Fatalf("retry = %d", rc)
	}
	r := getInitial(t, dir)
	if r.State != journal.Started || r.Attempts != 0 || r.Retry != journal.Explicit || r.ClosedPRs == nil || r.Cursor != "45" {
		t.Fatalf("unexpected record: %+v", r)
	}
}
func TestReconcileBlockedWritesReceiptBeforeNotice(t *testing.T) {
	e, dir := initialTestEngine(t)
	putInitial(t, dir, journal.Initial{Attempts: 1, State: journal.Blocked, Reason: journal.NoAssociatedPR, Nonce: strings.Repeat("a", 32), Cursor: "0", Retry: journal.Ordinary})
	if rc := e.ReconcileInitial(context.Background()); rc != 0 {
		t.Fatalf("reconcile = %d", rc)
	}
	r := getInitial(t, dir)
	if !r.NoticeSent {
		t.Fatalf("delivery not recorded: %+v", r)
	}
	body, err := os.ReadFile(filepath.Join(e.Runtime, "post"))
	if err != nil || !strings.Contains(string(body), "<!-- issue-dev:blocked:"+strings.Repeat("a", 32)+" -->") {
		t.Fatalf("body %q err %v", body, err)
	}
}
func TestReconcileConsumesNewOwnerRetry(t *testing.T) {
	e, dir := initialTestEngine(t)
	nonce := strings.Repeat("a", 32)
	putInitial(t, dir, journal.Initial{Attempts: 1, State: journal.Blocked, Reason: journal.NoAssociatedPR, Nonce: nonce, NoticeSent: true, Cursor: "10", Retry: journal.Ordinary})
	comments := `[{"id":11,"body":"<!-- issue-dev:blocked:` + nonce + ` -->\n<!-- issue-dev:status:initial -->","user":{"type":"User","login":"yDog-1"},"created_at":"2025-01-01T00:00:00Z","updated_at":"2025-01-01T00:00:01Z"},{"id":12,"body":"/agent retry\nplease","user":{"type":"User","login":"yDog-1"},"created_at":"2025-01-01T00:00:02Z","updated_at":"2025-01-01T00:00:02Z"}]`
	if err := os.WriteFile(filepath.Join(e.Runtime, "comments"), []byte(comments), 0600); err != nil {
		t.Fatal(err)
	}
	if rc := e.ReconcileInitial(context.Background()); rc != 0 {
		t.Fatalf("reconcile = %d", rc)
	}
	r := getInitial(t, dir)
	if r.State != journal.Started || r.Cursor != "12" || r.Retry != journal.Explicit {
		t.Fatalf("unexpected record: %+v", r)
	}
}
func TestAbandonmentStopsRetryAndReconciliation(t *testing.T) {
	e, dir := initialTestEngine(t)
	putInitial(t, dir, journal.Initial{State: journal.Blocked, Reason: journal.PRClosed, Nonce: strings.Repeat("a", 32), Cursor: "0", Retry: journal.Ordinary})
	if err := os.WriteFile(filepath.Join(dir, "initial-abandoned"), []byte("unknown"), 0600); err != nil {
		t.Fatal(err)
	}
	if e.RetryInitial(context.Background(), 7) == 0 || e.ReconcileInitial(context.Background()) == 0 {
		t.Fatal("unverified abandonment must defer")
	}
	if _, err := os.Stat(filepath.Join(e.Runtime, "post")); !os.IsNotExist(err) {
		t.Fatal("unexpected status write")
	}
}
