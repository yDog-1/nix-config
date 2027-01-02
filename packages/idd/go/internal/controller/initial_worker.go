package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"idd/internal/github"
	"idd/internal/journal"
	"idd/internal/statedir"
)

func (e Engine) runInitial(ctx context.Context, n github.Number, role, id, dispatch string, parent github.Number) (code int) {
	beforeJournalWrite := true
	defer func() {
		if beforeJournalWrite {
			e.confirmExit(ctx)
		}
	}()
	first, result := e.PlanInitial(ctx, n, parent)
	if result != 0 {
		return selectedExit(result)
	}
	if role != "" && (role != "issue" || id != n.String() || dispatch != first.Dispatch) {
		return 0
	}
	repoLock, err := e.LockInitialRepo()
	if err != nil {
		return claimExit(err)
	}
	defer repoLock.Close()
	if _, result := e.InitialSlot(ctx, n, 0, false, 0); result != 0 {
		return selectedExit(result)
	}
	if result := e.InitialInventory(ctx); result != 0 {
		return selectedExit(result)
	}
	if err := os.MkdirAll(first.Job, 0700); err != nil {
		return 1
	}
	job, err := journal.OpenLockedJob(first.Job)
	if err != nil {
		return claimExit(err)
	}
	defer job.Close()
	p, result := e.PlanInitial(ctx, n, parent)
	if result != 0 || first.Dispatch != p.Dispatch || !e.Enabled() {
		return selectedExit(result)
	}
	var base struct{ Base string }
	if err := json.Unmarshal([]byte(p.Snapshot), &base); err != nil || base.Base == "" {
		return 1
	}
	old, err := job.ReadInitial()
	newJournal := errors.Is(err, os.ErrNotExist)
	var state journal.Initial
	if newJournal {
		s, err := parseInitialSnapshot(p.Snapshot)
		if err != nil || s.ClosedPRs == nil {
			return 1
		}
		state = journal.Initial{Cursor: "0", ClosedPRs: s.ClosedPRs, Retry: journal.Ordinary}
	} else if err != nil {
		return 1
	} else {
		state = old.Initial
	}
	if parent.Valid() {
		state.Parent = parent.String()
	} else {
		state.Parent = ""
	}
	r := CheckoutRequest{Role: IssueRole, Kind: IssueSnapshot, ID: n, Number: n, Base: base.Base, Record: p.Record}
	preflight, cancel := context.WithTimeout(ctx, 2*time.Minute)
	fetched, preflightErr := e.FetchTreeRefs(preflight, r)
	fetchFailed := preflightErr != nil
	var tree string
	if preflightErr == nil {
		tree, preflightErr = e.PrepareTree(preflight, fetched)
	}
	cancel()
	fresh, snapshot, err := e.initialSnapshot(ctx, n)
	if err != nil {
		return 1
	}
	if *snapshot.HasPR || !sameInitialBase(fresh, base.Base) || e.AuthorizeInitial(ctx, fresh, n, parent) != 0 {
		return 0
	}
	if _, status := e.InitialSlot(ctx, n, n, false, 0); status != 0 || e.InitialInventory(ctx) != 0 {
		return 0
	}
	if e.InitialDependencies(ctx, n, parent) != 0 {
		return 0
	}
	fresh, snapshot, err = e.initialSnapshot(ctx, n)
	if err != nil {
		return 1
	}
	if *snapshot.HasPR || !sameInitialBase(fresh, base.Base) || e.AuthorizeInitial(ctx, fresh, n, parent) != 0 || !e.Enabled() {
		return 0
	}
	implementation, err := effectiveImplementation(state, snapshot)
	if err != nil {
		return 1
	}
	if implementation == "closed" {
		if newJournal {
			beforeJournalWrite = false
			if _, err := BlockInitial(job, state, journal.PRClosed); err != nil {
				return 1
			}
		}
		return 0
	}
	if errors.Is(preflightErr, ErrStaleInitial) {
		why := "未試行のworktreeに最新ベースが含まれず、安全にfast-forwardできません。既存の作業は保持しました。"
		e.Log("%s Issue #%s: %s", e.Repo, n, why)
		if err := e.publishInitialWait(ctx, n, parent, "**自動初回実装: worktreeの更新待ち**\n\n"+why); err != nil {
			e.Log("%s Issue #%s: worktree wait notification deferred", e.Repo, n)
		}
		return 0
	}
	state.Attempts, state.State, state.Exited = p.Attempts+1, journal.Started, preflightErr != nil
	state.Reason, state.Nonce, state.NoticeID, state.NoticeSent = "", "", "", false
	beforeJournalWrite = false
	if err := WriteInitial(job, state); err != nil {
		return 1
	}
	if preflightErr != nil {
		// The existing attempt record durably says Exited and this path
		// cannot start Pi. Leave retry eligibility to the issue journal.
		e.confirmExit(ctx)
	}
	diagnostic := newInitialDiagnostic(state)
	diagnostic.Stage, diagnostic.Process = "prepare", processNotStarted
	if fetchFailed {
		diagnostic.Stage = "fetch"
	} else if preflightErr == nil {
		diagnostic.Checkpoint = "worktree-prepared"
	}
	diagnosticID, err := startInitialDiagnostic(job, diagnostic)
	if err != nil {
		e.Log("initial diagnostic: could not record attempt")
	}
	persistDiagnostic := func() error {
		if diagnosticID == "" {
			return nil
		}
		return saveInitialDiagnostic(job, diagnosticID, diagnostic)
	}
	e, log, err := e.attemptLog(p.Job, p.Event, state.Attempts)
	if err != nil {
		e.confirmExit(ctx)
		return 1
	}
	defer log.Close()
	defer func() { e.Log("worker exited with status %d", code) }()
	e.Log("%s issue#%s event %.12s attempt %d", e.Repo, n, p.Event, state.Attempts)
	if preflightErr != nil {
		e.Log("%s", preflightErr)
		if fetchFailed {
			return 1
		}
		return processExit(preflightErr)
	}
	w := piWork{Kind: "issue", Role: "issue", Event: p.Event, Tree: tree, Job: p.Job,
		Number: n, ID: n, Parent: parent, Base: base.Base, BaseHead: fetched.BaseHead, Attempts: state.Attempts}
	diagnostic.Stage, diagnostic.Process = "launch", processUnknown
	if err := persistDiagnostic(); err != nil {
		e.Log("initial diagnostic: could not record launch stage")
	}
	code, launch, process := e.runPiObserved(ctx, w, workerDuration(), startReceipt{job.ReplaceReceipt, job.ReadReceipt}, nil, func() error {
		diagnostic.Stage = "pi-exec"
		return persistDiagnostic()
	})
	diagnostic.Process = process
	if err := persistDiagnostic(); err != nil {
		e.Log("initial diagnostic: could not record process outcome")
	}
	if ctx.Err() != nil || launch == piUnconfirmed {
		return max(1, code)
	}
	if code != 0 || launch == piNotLaunched {
		state.Exited = true
		if err := WriteInitial(job, state); err != nil {
			return 1
		}
		e.confirmExit(ctx)
		return code
	}
	fresh, _ = e.Legacy(ctx, "", "issue_snapshot", n.String())
	if observed, err := parseInitialSnapshot(fresh); err == nil {
		diagnostic.PRAtExit = observedInitialPR(state, observed)
		if err := persistDiagnostic(); err != nil {
			e.Log("initial diagnostic: could not record exit-time PR outcome")
		}
	}
	finished, err := FinishInitial(job, state, fresh)
	if err != nil {
		return 1
	}
	if finished.State == journal.Done {
		e.Log("finished %s Issue #%s: associated PR confirmed", e.Repo, n)
	} else {
		e.Log("%s Issue #%s blocked: %s", e.Repo, n, finished.Reason)
	}
	return 0
}

func sameInitialBase(snapshot, expected string) bool {
	var data struct{ Base string }
	return json.Unmarshal([]byte(snapshot), &data) == nil && data.Base == expected
}

func selectedExit(selection int) int {
	if selection == 2 {
		return 1
	}
	return 0
}

func claimExit(err error) int {
	if errors.Is(err, statedir.ErrBusy) {
		return 0
	}
	return 1
}
