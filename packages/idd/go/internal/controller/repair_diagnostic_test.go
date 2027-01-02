package controller

import (
	"encoding/json"
	"strings"
	"testing"

	"idd/internal/statedir"
)

func TestRepairOutcomeRequiresMatchingTargetAndStart(t *testing.T) {
	start, result := strings.Repeat("a", 40), strings.Repeat("b", 40)
	before := repairObservation{Number: 87, RepositoryID: "R_fixture", PRID: "PR_fixture", IssueID: "I_fixture",
		workerPRSnapshot: workerPRSnapshot{Trusted: true, State: "OPEN", Head: start, HeadRef: "issue-dev/issue-42", Base: "main", Issue: 42}}
	target := before.target(87, 42)
	if target == "" {
		t.Fatal("fixture target is invalid")
	}
	for _, tc := range []struct {
		name string
		edit func(*repairObservation)
	}{
		{"repository", func(s *repairObservation) { s.RepositoryID += "other" }},
		{"PR", func(s *repairObservation) { s.PRID += "other" }},
		{"issue", func(s *repairObservation) { s.IssueID += "other" }},
		{"branch", func(s *repairObservation) { s.HeadRef += "other" }},
		{"untrusted", func(s *repairObservation) { s.Trusted = false }},
		{"missing HEAD", func(s *repairObservation) { s.Head = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := repairDiagnostic{Attempt: repairAttempt{Head: start}, Target: target, Outcome: "unverified"}
			after := before
			after.Head = result
			tc.edit(&after)
			d.observeOutcome(87, 42, before, after)
			if d.ResultHead != "" || d.Outcome != "unverified" {
				t.Fatalf("unmatched outcome was accepted: %+v", d)
			}
		})
	}
	stale := repairDiagnostic{Attempt: repairAttempt{Head: result}, Target: target}
	stale.observeOutcome(87, 42, before, before)
	if stale.ResultHead != "" {
		t.Fatal("observation for a different start HEAD was accepted")
	}
}

func TestRepairOutcomeIgnoresExistingReplyToEditedFinding(t *testing.T) {
	start, result := strings.Repeat("a", 40), strings.Repeat("b", 40)
	before := repairObservation{Number: 87, RepositoryID: "R_fixture", PRID: "PR_fixture", IssueID: "I_fixture",
		workerPRSnapshot: workerPRSnapshot{Trusted: true, State: "OPEN", Head: start, HeadRef: "issue-dev/issue-42", Base: "main", Issue: 42},
		// Editing a finding after a reply makes it outstanding again.
		RepairFindingIDs: []string{"finding"}, RepairReplies: []repairReply{{ID: "old", Target: "finding"}}}
	after := before
	after.Head = result // an unrelated change, with no new reply to the finding
	after.RepairReplies = []repairReply{{ID: "old", Target: "finding"}, {ID: "new-unrelated", Target: "other"}}
	d := repairDiagnostic{Attempt: repairAttempt{Head: start}, Target: before.target(87, 42)}
	d.observeOutcome(87, 42, before, after)
	if d.ResultHead != result || d.ReviewReplies != 0 {
		t.Fatalf("old reply was attributed to this attempt: %+v", d)
	}
	after.RepairReplies = append(after.RepairReplies, repairReply{ID: "new", Target: "finding"})
	d.observeOutcome(87, 42, before, after)
	if d.ReviewReplies != 1 {
		t.Fatalf("new reply did not count: %+v", d)
	}
}

func TestRepairTimelineKeepsFaultsAndMismatchesSeparate(t *testing.T) {
	dir, err := statedir.TryLock(t.TempDir(), "reconcile.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	head, other, event, target := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 64), strings.Repeat("d", 64)
	const secret = "TOKEN_fixture_secret /local/path"
	for _, tc := range []struct {
		name, want string
		edit       func(*repairDiagnostic)
	}{
		{"missing child result", "起動確認 / 終了不明", func(d *repairDiagnostic) { d.Process = processUnknown }},
		{"nonzero", "`exited-nonzero`", func(d *repairDiagnostic) { d.Process = processNonzero }},
		{"signaled", "`externally-terminated`", func(d *repairDiagnostic) { d.Process = processSignaled }},
		{"not launched", "`not-started`", func(d *repairDiagnostic) { d.Launch, d.Process = "not-started", processNotStarted }},
		{"mismatched target", "起動・終了不明", func(d *repairDiagnostic) { d.Target = strings.Repeat("e", 64) }},
		{"mismatched start", "起動・終了不明", func(d *repairDiagnostic) { d.Attempt.Head = other }},
		{"corrupt process", "起動確認 / 終了不明", func(d *repairDiagnostic) { d.Process = workerProcess(secret) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := repairAttempt{Index: 1, Attempt: 1, Event: event, Head: head}
			d := repairDiagnostic{Attempt: a, Target: target, Launch: "confirmed", Process: processZero,
				ProcessEvidence: "child-wait", ResultHead: secret, OutcomeEvidence: "github-pr-snapshot", Outcome: "updated-pr-head"}
			tc.edit(&d)
			raw, err := json.Marshal(d)
			if err != nil || dir.Replace(a.receipt(42), string(raw)) != nil {
				t.Fatal("failed to write fault fixture")
			}
			got := repairTimeline(dir, 42, target, head, []repairAttempt{a})
			if !strings.Contains(got, tc.want) || !strings.Contains(got, "成果・現在HEADとの関係: 不明") ||
				strings.Contains(got, secret) || strings.Contains(got, "exited-zero") {
				t.Fatalf("unexpected fault timeline: %s", got)
			}
			duplicate := a
			duplicate.Index++
			if got := repairTimeline(dir, 42, target, head, []repairAttempt{a, duplicate}); strings.Contains(got, "#1") {
				t.Fatalf("duplicate event/attempt rendered: %s", got)
			}
		})
	}
	zero := 0
	a := repairAttempt{Index: 1, Attempt: 1, Event: event, Head: head,
		Progress: &repairProgress{Head: other, Target: strings.Repeat("e", 64), Reason: "no-check-recovery", Decision: "not-adopted", Recovered: &zero}}
	d := repairDiagnostic{Attempt: a, Target: target, Launch: "confirmed", Process: processZero,
		ProcessEvidence: "child-wait", ResultHead: other, OutcomeEvidence: "github-pr-snapshot", Outcome: "updated-pr-head"}
	if err := saveRepairDiagnostic(dir, 42, d); err != nil {
		t.Fatal(err)
	}
	got := repairTimeline(dir, 42, target, head, []repairAttempt{a})
	if !strings.Contains(got, "通知時HEADとは別（関連不明）") || strings.Contains(got, "no-check-recovery") {
		t.Fatalf("unrelated observation was presented as current or credited: %s", got)
	}
}
