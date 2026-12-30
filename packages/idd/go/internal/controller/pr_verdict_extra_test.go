package controller

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSelectReviewCommentPrefersOwnedCurrentThenLowestID(t *testing.T) {
	raw := json.RawMessage(`[{"id":1,"body":"x\n<!-- issue-dev:review-result:old -->","user":{"type":"User","login":"ydog-1"}},{"id":4,"body":"x\n<!-- issue-dev:status:review -->","user":{"type":"User","login":"YDOG-1"}},{"id":2,"body":"x\n<!-- issue-dev:status:review -->","user":{"type":"Bot","login":"ydog-1"}},{"id":3,"body":"x\n<!-- issue-dev:status:review -->","user":{"type":"User","login":"ydog-1"}}]`)
	got, err := selectReviewComment(raw, "<!-- issue-dev:review-result:old -->")
	if err != nil || got == nil || got.ID.String() != "3" {
		t.Fatalf("got %#v: %v", got, err)
	}
}
func TestSuccessfulDeliveryClearsMatchingStart(t *testing.T) {
	tx, f := setup(t)
	if err := tx.StageReviewResult(json.RawMessage(snap()), testEvent, 1, testHead, "REVIEW-RESULT "+testHead+" NO-FINDINGS"); err != nil {
		t.Fatal(err)
	}
	start := filepath.Join(tx.Job, "review-start")
	if err := os.WriteFile(start, []byte(testEvent+" extra\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := tx.DeliverReviewResult(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.writes != 1 {
		t.Fatal(f.writes)
	}
	for _, p := range []string{start, tx.ResultFile} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s still exists", p)
		}
	}
}
func TestAuthorizedMergeHandoffDoesNotVetoCommittedPUT(t *testing.T) {
	dir := t.TempDir()
	e := Engine{State: dir, Repo: "yDog-1/repo", Stderr: io.Discard}
	marker := filepath.Join(dir, "merge-enabled")
	for _, name := range []string{"enabled", "merge-enabled"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("MERGE_CALLS", filepath.Join(dir, "calls"))
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$MERGE_CALLS\"\nprintf '%s\\n' '{\"merged\":true}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	tx := e.reviewTransaction(PRPlan{Number: 7, Job: dir, Record: filepath.Join(dir, "event")})
	adapter := tx.IO.(LegacyVerdictIO)
	adapter.Legacy = func(context.Context, string, string, ...string) (string, error) { return snap(), nil }
	put := adapter.MergePUT
	adapter.MergePUT = func(ctx context.Context, n int, head string) (json.RawMessage, error) {
		if err := os.Remove(marker); err != nil {
			return nil, err
		}
		return put(ctx, n, head)
	}
	tx.IO = adapter
	proposal(t, tx)
	if err := tx.TryMerge(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := "api --method PUT repos/yDog-1/repo/pulls/7/merge -f sha=" + testHead + " -f merge_method=squash\n"
	got, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || string(got) != want {
		t.Fatalf("PUT calls = %q, err = %v", got, err)
	}
}

func TestLegacyAdapterUsesOnlyNarrowOperations(t *testing.T) {
	var calls []string
	a := LegacyVerdictIO{Legacy: func(_ context.Context, input, op string, args ...string) (string, error) {
		calls = append(calls, op+":"+input+":"+strings.Join(args, "|"))
		return `{}`, nil
	}, MergePUT: func(context.Context, int, string) (json.RawMessage, error) {
		return json.RawMessage(`{"merged":true}`), nil
	}}
	ctx := context.Background()
	_, _ = a.Snapshot(ctx, 4)
	_, _ = a.Comments(ctx, 4)
	_ = a.PostComment(ctx, 4, "body")
	_ = a.UpdateComment(ctx, "7", "body")
	_, _ = a.Merge(ctx, 4, testHead)
	want := []string{"pr_snapshot::4", "issue_comments::4", "post_issue_comment::4|body", "update_issue_comment::7|body"}
	if strings.Join(calls, ",") != strings.Join(want, ",") {
		t.Fatal(calls)
	}
}
