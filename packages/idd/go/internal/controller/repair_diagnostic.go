package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"idd/internal/github"
	"idd/internal/statedir"
)

// Receipts describe observations, never admission or merge authorization. The
// sequence number is the durable reservation index, not the per-event counter.
type repairAttempt struct {
	Index, Attempt int
	Event, Head    string
	Progress       *repairProgress `json:"progress,omitempty"`
}

type repairProgress struct {
	Head, Target, Reason, Decision string
	Recovered                      *int
	Credited                       int
}

type repairDiagnostic struct {
	Attempt                  repairAttempt
	Target, ResultHead       string
	Launch, ProcessEvidence  string
	Process                  workerProcess
	Outcome, OutcomeEvidence string
	Recovered, NewFailures   int
	ReviewReplies            int
}

type repairReply struct{ ID, Target string }

type repairObservation struct {
	workerPRSnapshot
	Number                      github.Number
	RepositoryID, PRID, IssueID string
	RepairFindingIDs            []string
	RepairReplies               []repairReply
	RepairEvidence              *struct{ FailedChecks, PassedChecks []string }
}

var repairNodeID = regexp.MustCompile(`^[A-Za-z0-9_=-]{1,128}$`)

func (s repairObservation) target(number, issue github.Number) string {
	if !s.Trusted || s.State != "OPEN" || s.Number != number || s.Issue != issue ||
		!repairHead.MatchString(s.Head) || !repairNodeID.MatchString(s.RepositoryID) ||
		!repairNodeID.MatchString(s.PRID) || !repairNodeID.MatchString(s.IssueID) {
		return ""
	}
	return prDigest(s.RepositoryID + ":" + s.PRID + ":" + s.IssueID)
}

func (a repairAttempt) valid() bool {
	return a.Index >= 1 && a.Index <= 24 && a.Attempt >= 1 && a.Attempt <= 3 &&
		repairHash.MatchString(a.Event) && repairHead.MatchString(a.Head)
}

func (a repairAttempt) receipt(issue github.Number) string {
	return fmt.Sprintf("repair-diagnostic-%s-%02d-%s.json", issue, a.Index, a.Event)
}

func saveRepairDiagnostic(dir *statedir.Locked, issue github.Number, d repairDiagnostic) error {
	if !d.Attempt.valid() || !issue.Valid() {
		return fmt.Errorf("invalid repair diagnostic key")
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return dir.Replace(d.Attempt.receipt(issue), string(raw)+"\n")
}

func (e Engine) observeRepairOutcome(ctx context.Context, p PRPlan, before repairObservation, d *repairDiagnostic) {
	if d.Target == "" || ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := e.Legacy(ctx, "", "pr_snapshot", p.Number.String())
	var after repairObservation
	if err == nil && json.Unmarshal([]byte(raw), &after) == nil {
		d.observeOutcome(p.Number, p.ID, before, after)
	}
}

func (d *repairDiagnostic) observeOutcome(number, issue github.Number, before, after repairObservation) {
	if d.Target == "" || after.target(number, issue) != d.Target || before.target(number, issue) != d.Target ||
		before.Head != d.Attempt.Head || after.HeadRef != before.HeadRef || after.Base != before.Base {
		return
	}
	d.ResultHead, d.OutcomeEvidence = after.Head, "github-pr-snapshot"
	d.Outcome = "same-pr-head"
	if d.ResultHead != d.Attempt.Head {
		d.Outcome = "updated-pr-head"
		// A newly observed tagged reply to an outstanding finding is a
		// reported repair, not independent confirmation of a fix.
		seen := make(map[string]bool, len(before.RepairReplies))
		for _, reply := range before.RepairReplies {
			seen[reply.ID] = true
		}
		var targets []string
		for _, reply := range after.RepairReplies {
			if reply.ID != "" && !seen[reply.ID] {
				targets = append(targets, reply.Target)
			}
		}
		d.ReviewReplies = intersectionCount(before.RepairFindingIDs, targets)
	}
	d.Recovered, d.NewFailures = -1, -1
	if before.RepairEvidence != nil && after.RepairEvidence != nil {
		d.Recovered = intersectionCount(before.RepairEvidence.FailedChecks, after.RepairEvidence.PassedChecks)
		d.NewFailures = intersectionCount(before.RepairEvidence.PassedChecks, after.RepairEvidence.FailedChecks)
	}
}

func intersectionCount(before, after []string) int {
	seen := make(map[string]bool, len(before))
	for _, id := range before {
		seen[id] = true
	}
	n := 0
	for _, id := range after {
		if seen[id] {
			n++
			delete(seen, id)
		}
	}
	return n
}

// On admission the next reservation preserves the preceding policy decision.
// A no-progress stop has no next reservation, so keep that observation here.
func (r *prReconciler) recordRepairStop(target string, stop prStop) {
	if len(r.repairAttempts) > 24 {
		return
	}
	a := r.repairAttempts[len(r.repairAttempts)-1]
	if !a.valid() {
		return
	}
	status := "unknown"
	if a.Progress.valid(target) && a.Progress.Decision == "not-adopted" {
		status = "not-adopted"
	} else {
		a.Progress = nil
	}
	raw, err := json.Marshal(struct {
		Attempt                        repairAttempt
		Head, Target, Decision, Reason string
	}{a, stop.head, target, status, stop.reason})
	if err != nil || r.lock.Replace(fmt.Sprintf("repair-progress-stop-%s-%02d.json", stop.key, a.Index), string(raw)+"\n") != nil {
		r.e.Log("repair diagnostic: could not record stop observation")
	}
}

func (p *repairProgress) valid(target string) bool {
	if p == nil || target == "" || p.Target != target || !repairHead.MatchString(p.Head) ||
		p.Recovered == nil || !validCheckCount(*p.Recovered) || !validCheckCount(p.Credited) {
		return false
	}
	switch p.Reason {
	case "ci-recovered":
		return p.Decision == "adopted" && p.Credited > 0 && p.Credited <= *p.Recovered
	case "same-head", "no-check-recovery", "already-credited", "ineligible-check-evidence":
		return p.Decision == "not-adopted" && p.Credited == 0
	}
	return false
}

func (p *repairProgress) status(target string) string {
	if p == nil {
		return "不明 `not-evaluated`"
	}
	if !p.valid(target) {
		return "不明 `unverified-policy-evidence`（ポリシー観測を照合できません）"
	}
	decision := "不採用"
	if p.Decision == "adopted" {
		decision = "採用"
	}
	return fmt.Sprintf("%s `%s`（失敗→成功 %d、採用 %d、観測HEAD `%s`）", decision, p.Reason, *p.Recovered, p.Credited, p.Head[:12])
}

func validCheckCount(n int) bool { return n >= 0 && n <= 100 }

func (d repairDiagnostic) processStatus() string {
	switch {
	case d.Launch == "confirmed" && d.ProcessEvidence == "child-wait":
		switch d.Process {
		case processZero, processNonzero, processSignaled:
			return "起動確認 / `" + string(d.Process) + "`"
		}
	case d.Launch == "not-started" && d.Process == processNotStarted:
		return "未起動 / `not-started`"
	}
	if d.Launch == "confirmed" {
		return "起動確認 / 終了不明"
	}
	return "起動・終了不明"
}

func (d repairDiagnostic) confirmedOutcome() bool {
	return d.OutcomeEvidence == "github-pr-snapshot" && repairHead.MatchString(d.ResultHead) &&
		((d.Outcome == "same-pr-head" && d.ResultHead == d.Attempt.Head) ||
			(d.Outcome == "updated-pr-head" && d.ResultHead != d.Attempt.Head))
}

func (d repairDiagnostic) outcomeStatus(currentHead string) string {
	if !d.confirmedOutcome() {
		return "成果・現在HEADとの関係: 不明"
	}
	label := "同じPR HEAD（更新なし）"
	if d.Outcome == "updated-pr-head" {
		label = "PR HEAD更新を確認"
	}
	relation := "通知時HEADと一致"
	if currentHead != d.ResultHead {
		relation = "通知時HEADとは別（関連不明）"
	}
	result := fmt.Sprintf("%s `%s`（%s）", label, d.ResultHead[:12], relation)
	if validCheckCount(d.Recovered) && validCheckCount(d.NewFailures) {
		result += fmt.Sprintf("、終了時CI: 失敗→成功 %d / 成功→失敗 %d", d.Recovered, d.NewFailures)
	} else {
		result += "、終了時CI変化: 不明"
	}
	if d.Outcome == "updated-pr-head" && validCheckCount(d.ReviewReplies) && d.ReviewReplies > 0 {
		result += fmt.Sprintf("、レビュー指摘への修正報告 %d 件（独立確認なし）", d.ReviewReplies)
	}
	return result
}

func repairTimeline(dir *statedir.Locked, issue github.Number, target, head string, attempts []repairAttempt) string {
	if len(attempts) == 0 || len(attempts) > 24 {
		return "\n\n試行ごとの記録: 不明"
	}
	var b strings.Builder
	b.WriteString("\n\n試行ごとの記録（CI進展はポリシー観測間の比較であり、試行の因果関係を証明しません）:")
	seen := map[string]bool{}
	for i, a := range attempts {
		if !a.valid() || a.Index != i+1 {
			return "\n\n試行ごとの記録: 不明"
		}
		key := fmt.Sprintf("%s:%d", a.Event, a.Attempt)
		if seen[key] {
			return "\n\n試行ごとの記録: 不明"
		}
		seen[key] = true
		var d repairDiagnostic
		raw, err := dir.Read(a.receipt(issue), 4096)
		process, outcome := "起動・終了不明", "成果・現在HEADとの関係: 不明"
		progress := a.Progress.status(target)
		if err == nil && json.Unmarshal([]byte(raw), &d) == nil && target != "" && d.Target == target &&
			d.Attempt.Index == a.Index && d.Attempt.Attempt == a.Attempt && d.Attempt.Event == a.Event && d.Attempt.Head == a.Head {
			process, outcome = d.processStatus(), d.outcomeStatus(head)
			if a.Progress.valid(target) && d.confirmedOutcome() && a.Progress.Head != d.ResultHead {
				progress += "（終了時HEADとは別、試行との関連不明）"
			}
		}
		fmt.Fprintf(&b, "\n- #%d (イベント内 %d、開始HEAD `%s`): %s / %s / CI進展: %s", a.Index, a.Attempt, a.Head[:12], process, outcome, progress)
	}
	return b.String()
}
