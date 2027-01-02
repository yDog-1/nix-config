package controller

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"idd/internal/command"
	"idd/internal/github"
	"idd/internal/statedir"
)

func PRCandidateNumber(raw string) (github.Number, error) {
	var candidate struct{ Number github.Number }
	err := json.Unmarshal([]byte(raw), &candidate)
	return candidate.Number, err
}

func (e Engine) selectPR(ctx context.Context, number github.Number, candidate string) (PRPlan, int) {
	p, selection := e.PlanPR(ctx, number, candidate)
	var s prIntakeSnapshot
	if json.Unmarshal([]byte(p.Snapshot), &s) == nil && s.Review == nil && s.OrdinaryCI != nil && len(s.OrdinaryCI.Blockers) != 0 {
		// The adapter reports fixed reason codes, never raw check or policy text.
		e.Log("%s PR #%s: ordinary CI: %s", e.Repo, number, strings.Join(s.OrdinaryCI.Blockers, ", "))
	}
	switch selection {
	case 3:
		if err := e.cleanupMergedObserved(ctx, number, p.Snapshot, e.worktreeDeps()); err != nil {
			e.Log("cleanup failed for %s PR #%s", e.Repo, number)
		}
		return p, 1
	case 2:
		e.Log("snapshot unavailable: %s pr #%s", e.Repo, number)
	}
	return p, selection
}

func (e Engine) DetectPR(ctx context.Context, number github.Number, candidate string) int {
	p, selection := e.selectPR(ctx, number, candidate)
	if selection != 2 {
		if err := e.reconcilePRStops(ctx, number, p.Snapshot); err != nil {
			e.Log("%s PR #%s: stop notification deferred", e.Repo, number)
		}
	}
	if selection != 0 {
		return selectedExit(selection)
	}
	if err := os.MkdirAll(p.Job, 0700); err != nil {
		return 1
	}
	if p.Role == "issue" {
		return processExit(e.QueueRepairWorker(ctx, p))
	}
	lock, err := statedir.TryLock(p.Job, "lock")
	if err != nil {
		return claimExit(err)
	}
	if err := lock.Close(); err != nil {
		return 1
	}
	return processExit(e.LaunchWorker(ctx, "pr", number, p.Role, p.ID, p.Dispatch, 0))
}

func (e Engine) RunWorker(ctx context.Context, kind string, n github.Number, role, id, dispatch string, parent github.Number) int {
	if kind == "issue" {
		return e.runInitial(ctx, n, role, id, dispatch, parent)
	}
	return e.runPR(ctx, n, role, id, dispatch)
}

func (e Engine) mergeEnabled() bool {
	return e.Enabled() && regular(filepath.Join(e.State, "merge-enabled"))
}

func (e Engine) reviewTransaction(p PRPlan) ReviewTransaction {
	return ReviewTransaction{Repo: e.Repo, Number: int(p.Number), Job: p.Job, Record: p.Record,
		ResultFile: filepath.Join(p.Job, "review-result.pending"), IO: LegacyVerdictIO{
			Legacy: e.Legacy, IsEnabled: e.Enabled, IsMergeEnabled: e.mergeEnabled, Logger: e.Log,
			MergePUT: func(ctx context.Context, n int, sha string) (json.RawMessage, error) {
				if !matchHex(sha, 40) || !github.Number(n).Valid() {
					return nil, errors.New("invalid merge endpoint arguments")
				}
				ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				raw, err := command.Run(ctx, "gh", "api", "--method", "PUT", fmt.Sprintf("repos/%s/pulls/%d/merge", e.Repo, n), "-f", "sha="+sha, "-f", "merge_method=squash")
				return json.RawMessage(raw), err
			},
		},
	}
}

type workerPRSnapshot struct {
	Base, Head, HeadRef, BaseOID string
	Issue, LinkedIssue           github.Number
	CIInfraConfirmed             bool
	Trusted                      bool
	State                        string
}

func (s workerPRSnapshot) linkage() string {
	if s.LinkedIssue.Valid() {
		return s.LinkedIssue.String()
	}
	if s.Issue.Valid() {
		return s.Issue.String()
	}
	return "none"
}

func (e Engine) runPR(ctx context.Context, number github.Number, role, id, dispatch string) (code int) {
	first, selection := e.selectPR(ctx, number, "")
	if selection != 0 {
		if selection == 2 {
			// Only read-only planning failed. No attempt or Pi start
			// needs reconciliation, and no merged-PR cleanup ran.
			e.confirmExit(ctx)
		}
		return selectedExit(selection)
	}
	safeToSettle := true
	defer func() {
		if safeToSettle {
			e.confirmExit(ctx)
		}
	}()
	if role != "" && (role != first.Role || id != first.ID.String() || dispatch != first.Dispatch) {
		return 0
	}
	prJob := filepath.Join(e.State, "jobs", e.Repo, "pr-"+number.String())
	if err := os.MkdirAll(prJob, 0700); err != nil {
		return 1
	}
	reconcile, err := statedir.TryLock(prJob, "reconcile.lock")
	if err != nil {
		return claimExit(err)
	}
	defer reconcile.Close()
	if err := os.MkdirAll(first.Job, 0700); err != nil {
		return 1
	}
	job, err := statedir.TryLock(first.Job, "lock")
	if err != nil {
		return claimExit(err)
	}
	defer func() {
		if job != nil {
			job.Close()
		}
	}()
	unlockJob := func() { job.Close(); job = nil }
	p, selection := e.selectPR(ctx, number, "")
	if selection != 0 || p.Role != first.Role || p.ID != first.ID || p.Dispatch != first.Dispatch || !e.Enabled() {
		return selectedExit(selection)
	}
	tx := e.reviewTransaction(p)
	if p.DeliveryOnly {
		safeToSettle = false
		saved, err := job.Read("review-result.pending", 1<<20)
		if err != nil || tx.FinishSavedReview(json.RawMessage(saved), 3) != nil {
			return 1
		}
		return processExit(tx.DeliverReviewResult(ctx))
	}
	if p.Role == "pr" {
		merge, err := job.Exists(p.Event + ".event.merge")
		if err != nil {
			return 1
		}
		if merge {
			if p.EvidenceReview {
				return 1
			}
			safeToSettle = false
			log, err := os.OpenFile(filepath.Join(p.Job, p.Event+"-merge.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
			if err != nil {
				return 1
			}
			defer log.Close()
			tx.IO = e.mergeLogIO(p, log)
			if err := tx.TryMerge(ctx); err != nil {
				return 1
			}
			unlockJob()
			return processExit(e.cleanupAfterPR(ctx, number))
		}
	}
	var s workerPRSnapshot
	if err := json.Unmarshal([]byte(p.Snapshot), &s); err != nil || !matchHex(s.Head, 40) {
		return 1
	}
	r := CheckoutRequest{Role: CheckoutRole(p.Role), Kind: PRSnapshot, ID: p.ID, Number: number, Base: s.Base, Head: s.Head, HeadRef: s.HeadRef, BaseOID: s.BaseOID, Record: p.Record}
	preflight, cancel := context.WithTimeout(ctx, 2*time.Minute)
	fetched, preflightErr := e.FetchTreeRefs(preflight, r)
	fetchFailed := preflightErr != nil
	var tree string
	if preflightErr == nil && p.Role == "issue" {
		tree, preflightErr = e.PrepareTree(preflight, fetched)
	}
	cancel()
	var moved *MovedRefError
	if errors.As(preflightErr, &moved) {
		e.Log("%s", moved)
		return 0
	}
	if !e.Enabled() || ctx.Err() != nil {
		return 0
	}
	if p.EvidenceReview {
		fresh, selection := e.PlanPR(ctx, number, "")
		if selection != 0 || !fresh.EvidenceReview || fresh.Dispatch != p.Dispatch || !e.Enabled() {
			return selectedExit(selection)
		}
	}
	if p.Role == "pr" {
		saved, err := pendingReviewResult(tx.ResultFile)
		if err == nil {
			safeToSettle = false
			if err := tx.FinishSavedReview(json.RawMessage(saved), 3); err != nil {
				return 1
			}
			if err := job.Remove("review-result.pending"); err != nil {
				return 1
			}
			safeToSettle = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return 1
		}
	}
	var reservation RepairReservation
	if p.Role == "issue" {
		reservation, err = e.ReserveRepair(ctx, p, p.Repair, preflightErr != nil)
		if err == nil || errors.Is(err, errRepairReservationUnknown) {
			safeToSettle = false
		}
		if errors.Is(err, ErrRepairChanged) {
			return 0
		}
		if err != nil {
			return 1
		}
	}
	attempt := p.Attempts + 1
	var before repairObservation
	var diagnostic repairDiagnostic
	saveDiagnostic := func() error {
		return saveRepairDiagnostic(reconcile, p.ID, diagnostic)
	}
	persistDiagnostic := func() {
		if saveDiagnostic() != nil {
			e.Log("repair diagnostic: could not record observation")
		}
	}
	noteNoLaunch := func() {
		if p.Role == "issue" {
			diagnostic.Launch, diagnostic.Process, diagnostic.ProcessEvidence = "not-started", processNotStarted, "before-launch"
			persistDiagnostic()
		}
	}
	if p.Role == "issue" {
		_ = json.Unmarshal([]byte(p.Snapshot), &before)
		diagnostic = repairDiagnostic{
			Attempt: repairAttempt{Index: reservation.Index, Attempt: attempt, Event: p.Event, Head: s.Head,
				Progress: &repairProgress{Decision: "unknown", Reason: "not-evaluated"}},
			Target: before.target(p.Number, p.ID), Launch: "unknown", Process: processUnknown,
			ProcessEvidence: "unobserved", Outcome: "unverified", OutcomeEvidence: "unobserved",
		}
		// Never leave a positive no-launch receipt for an interrupted exec.
		if preflightErr != nil {
			noteNoLaunch()
		} else {
			persistDiagnostic()
		}
	}
	write := func(state, phase string) error {
		return job.Replace(filepath.Base(p.Record), fmt.Sprintf("%d %s %s %s\n", attempt, state, phase, s.Head))
	}
	confirmNoPi := func() error {
		if p.EvidenceReview {
			// Persist positive no-start evidence before settling the dispatch.
			// An interrupted prepare or ambiguous exec is not retryable.
			if err := write("started", "not-launched"); err != nil {
				return err
			}
		}
		e.confirmExit(ctx)
		return nil
	}
	phase := "prepare"
	if p.Role == "issue" && preflightErr != nil {
		phase = "prepare-failed"
	}
	safeToSettle = false
	if err := write("started", phase); err != nil {
		noteNoLaunch()
		return 1
	}
	if preflightErr != nil && confirmNoPi() != nil {
		return 1
	}
	e, log, err := e.attemptLog(p.Job, p.Event, attempt)
	if err != nil {
		noteNoLaunch()
		_ = confirmNoPi()
		return 1
	}
	defer log.Close()
	defer func() { e.Log("worker exited with status %d", code) }()
	e.Log("%s %s#%s event %.12s attempt %d", e.Repo, p.Role, p.ID, p.Event, attempt)
	if preflightErr != nil {
		e.Log("%s", preflightErr)
		if fetchFailed {
			return 1
		}
		return processExit(preflightErr)
	}
	if p.Role == "pr" {
		preflight, cancel := context.WithTimeout(ctx, 2*time.Minute)
		tree, err = e.PrepareTree(preflight, fetched)
		cancel()
		if err != nil {
			if confirmNoPi() != nil {
				return 1
			}
			return processExit(err)
		}
	}
	duration := workerDuration()
	if p.Role == "issue" {
		remaining, err := RemainingRepairTime(reservation)
		if err != nil {
			noteNoLaunch()
			if p.RepairOwner == "" && write("started", "prepare-failed") != nil {
				return 1
			}
			return 0
		}
		duration = repairDuration(int64(remaining / time.Second))
	}
	w := piWork{Kind: "pr", Role: p.Role, Number: number, ID: p.ID, Event: p.Event, Head: s.Head, Tree: tree, Job: p.Job,
		Base: s.Base, BaseHead: fetched.BaseHead, LinkedIssue: s.linkage(), InfrastructureFailure: s.CIInfraConfirmed, Attempts: attempt, Snapshot: p.Snapshot, EvidenceReview: p.EvidenceReview}
	var onExec func() error
	if p.Role == "issue" {
		onExec = func() error {
			diagnostic.Launch, diagnostic.ProcessEvidence = "confirmed", "exec-ack"
			return saveDiagnostic()
		}
	}
	code, launch, process := e.runPiObserved(ctx, w, duration, startReceipt{reconcile.Replace, reconcile.Read}, func() error { return write("started", "pi") }, onExec)
	if onExec != nil {
		diagnostic.Process = process
		switch process {
		case processNotStarted:
			diagnostic.Launch, diagnostic.ProcessEvidence = "not-started", "launch-failed"
		case processZero, processNonzero, processSignaled:
			diagnostic.ProcessEvidence = "child-wait"
		}
		persistDiagnostic() // preserve the child result even if GitHub is unavailable
		if diagnostic.Launch == "confirmed" {
			// The optional GitHub read must not interrupt the worker's existing
			// exit classification. Observe only after the event has been handled.
			defer func() {
				e.observeRepairOutcome(ctx, p, before, &diagnostic)
				if diagnostic.ResultHead != "" {
					persistDiagnostic()
				}
			}()
		}
	}
	if ctx.Err() != nil || launch == piUnconfirmed {
		return max(1, code)
	}
	if launch == piNotLaunched {
		if code == 0 && p.Role == "issue" && p.RepairOwner == "" && write("started", "prepare-failed") != nil {
			return 1
		}
		if confirmNoPi() != nil {
			return 1
		}
		return code
	}
	if code != 0 {
		if code < 124 {
			// Review retries use the existing attempt record. Repair admission also requires an exit phase.
			if p.Role == "issue" && write("started", "exited") != nil {
				return 1
			}
			e.confirmExit(ctx)
		}
		return code
	}
	if err := write("started", "result"); err != nil {
		return 1
	}
	last, previous, detail, withheld, err := reviewPiLines(filepath.Join(p.Job, "last.log"), s.Head)
	if err != nil {
		return 1
	}
	if last == "PR-STOP "+s.Head+" MANUAL-REQUIRED" {
		return processExit(write("blocked", "pi"))
	}
	tx = e.reviewTransaction(p)
	proposed := false
	if p.Role == "pr" {
		line, merge := reviewSignals(s.Head, last, previous, p.EvidenceReview)
		if last == "MERGE "+s.Head && merge && !withheld {
			if e.mergeEnabled() && s.Issue.Valid() {
				proposal, err := parseObject([]byte(p.Snapshot))
				if err != nil || writeVerdict(p.Record+".merge", proposal, "proposed") != nil {
					return 1
				}
				proposed = true
			} else {
				e.Log("merge proposed but disabled or not linked to a managed Issue")
			}
		}
		var hold *reviewHold
		if strings.HasPrefix(line, "REVIEW-RESULT "+s.Head+" WITHHELD ") && RenderReviewResult(s.Head, line) != "" {
			var snapshot prIntakeSnapshot
			if json.Unmarshal([]byte(p.Snapshot), &snapshot) != nil || snapshot.Number != p.Number {
				return 1
			}
			if last != line { // the detail precedes a contradictory WITHHELD/MERGE pair
				previous = detail
			}
			h := newReviewHold(e.Repo, snapshot, p.Event, attempt, line, previous,
				p.EvidenceReview || !evidenceSlotAbsent(p.Job, s.Head), reviewCheckPolicy(e.State, e.Repo, snapshot))
			if err := writeEvidenceState(p.Record+".hold", h); err != nil {
				return 1
			}
			hold = &h
		}
		if err := tx.stageReviewResult(json.RawMessage(p.Snapshot), p.Event, attempt, s.Head, line, hold); err != nil {
			return 1
		}
	}
	if err := write("done", "result"); err != nil {
		return 1
	}
	if p.Role == "pr" && regular(tx.ResultFile) {
		if err := tx.DeliverReviewResult(ctx); err != nil {
			return 1
		}
	}
	if proposed {
		if err := tx.TryMerge(ctx); err != nil {
			return 1
		}
	}
	e.Log("finished %s %s#%s event %.12s", e.Repo, p.Role, p.ID, p.Event)
	if p.Role == "pr" {
		unlockJob()
		return processExit(e.cleanupAfterPR(ctx, number))
	}
	return 0
}

func (e Engine) mergeLogIO(p PRPlan, log *os.File) VerdictIO {
	e.Stdout = &workerLog{tee: io.MultiWriter(log, e.Stdout)}
	e.Stderr = e.Stdout
	return e.reviewTransaction(p).IO
}

func (e Engine) cleanupAfterPR(ctx context.Context, n github.Number) error {
	raw, err := e.Legacy(ctx, "", "pr_snapshot", n.String())
	if err != nil {
		return nil
	}
	var s workerPRSnapshot
	if json.Unmarshal([]byte(raw), &s) == nil && s.Trusted && s.State == "MERGED" {
		return e.cleanupMergedObserved(ctx, n, raw, e.worktreeDeps())
	}
	return nil
}

func reviewSignals(head, last, previous string, evidence bool) (line string, merge bool) {
	if last != "MERGE "+head {
		return last, false
	}
	if strings.HasPrefix(previous, "REVIEW-RESULT "+head+" WITHHELD ") {
		return previous, false
	}
	if previous == "REVIEW-RESULT "+head+" NO-FINDINGS" {
		return previous, !evidence
	}
	return "", !evidence // legacy standalone merge signal; never in the evidence lane
}

func reviewPiLines(path, head string) (last, previous, detail string, withheld bool, err error) {
	file, err := os.Open(path)
	if err != nil {
		return "", "", "", false, err
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	lines.Buffer(make([]byte, 4096), 8<<20)
	lines.Split(splitPiLine)
	for lines.Scan() {
		if line := lines.Text(); strings.TrimSpace(line) != "" {
			withheld = withheld || strings.HasPrefix(line, "REVIEW-RESULT "+head+" WITHHELD ")
			last, previous, detail = line, last, previous
		}
	}
	if withheld && (last == "REVIEW-RESULT "+head+" NO-FINDINGS" ||
		(last == "MERGE "+head && !strings.HasPrefix(previous, "REVIEW-RESULT "+head+" WITHHELD "))) {
		last = "" // contradictory or misplaced signals do not become a positive verdict
	}
	return last, previous, detail, withheld, lines.Err()
}

// Treat the verdict as an exact line, not a line with a CR stripped by ScanLines.
func splitPiLine(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}
