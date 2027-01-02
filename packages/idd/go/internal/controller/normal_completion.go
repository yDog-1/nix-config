package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"idd/internal/github"
	"idd/internal/journal"
)

// Reconciliation appends evidence rather than normalizing the Bash journal to
// `complete`: the stopped generation and all its receipts remain inspectable.
// Both callers hold the repository and issue locks before taking PR locks.
func (e Engine) reconcileNormalCompletion(ctx context.Context, n github.Number, job *journal.LockedJob) error {
	prior, err := job.NormalCompletion()
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !exists {
		if !e.taskOwner(ctx, false) {
			return errors.New("owner account not verified")
		}
		if blocker, code := e.InitialSlot(ctx, n, n, false, 0); code != 0 {
			if blocker.Valid() {
				return fmt.Errorf("competing initial reservation for Issue #%s", blocker)
			}
			return errors.New("competing initial work or incomplete local inventory")
		}
	}
	return e.verifyNormalCompletion(ctx, n, job, prior, !exists)
}

func (e Engine) confirmNormalCompletion(ctx context.Context, n github.Number, dir string) error {
	job, err := journal.OpenClaimedJob(dir)
	if err != nil {
		return err
	}
	defer job.Close()
	prior, err := job.NormalCompletion()
	if err != nil {
		return err
	}
	return e.verifyNormalCompletion(ctx, n, job, prior, false)
}

func (e Engine) verifyNormalCompletion(ctx context.Context, n github.Number, job *journal.LockedJob, prior string, create bool) error {
	var candidate journal.NormalCompletionCandidate
	var err error
	if create {
		candidate, err = job.UnrecordedNormalCompletion()
	} else {
		candidate.InitialRecord, err = job.NormalCompletionInitial()
	}
	if err != nil {
		return err
	}
	client, err := github.New(e.Repo, e.Runtime, e.State, e.Config)
	if err != nil {
		return err
	}
	proof, err := client.NormalCompletion(ctx, n)
	if err != nil {
		return err
	}
	if !create {
		value, err := e.normalCompletionValue(n, candidate.Raw, proof)
		if err != nil {
			return err
		}
		if prior != value {
			return errors.New("stored completion does not match the current GitHub evidence and journal")
		}
	}
	prs := make([]uint64, 0, len(proof.RelatedPRs))
	for _, pr := range proof.RelatedPRs {
		prs = append(prs, uint64(pr))
	}
	locks, err := e.LockAbandonmentPRs(ctx, prs, time.Now())
	if err != nil {
		return err
	}
	defer locks.Close()
	check := func() error {
		if err := e.normalCompletionReceipts(n, candidate.ClosedPRs, proof.RelatedPRs); err != nil {
			return err
		}
		if create && e.InitialInventory(ctx) != 0 {
			return errors.New("competing managed PR or incomplete open PR inventory")
		}
		fresh, err := client.NormalCompletion(ctx, n)
		if err != nil {
			return err
		}
		if !proof.Equal(fresh) {
			return errors.New("GitHub evidence changed under related PR locks")
		}
		if err := e.requireIdleWorkers(ctx, n, prs); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !e.Enabled() {
			return errors.New("controller disabled before normal completion")
		}
		return nil
	}
	var comments []taskComment
	if candidate.HasStart {
		comments, err = e.readTaskComments(ctx, n, false)
		if err != nil {
			return err
		}
	}
	if err := check(); err != nil {
		return err
	}
	if !create {
		return nil
	}
	if candidate.HasStart {
		current, err := job.UnrecordedNormalCompletion()
		if err != nil {
			return err
		}
		if current.Raw != candidate.Raw || !current.HasStart {
			return errors.New("initial journal or start receipt changed before stopped status delivery")
		}
		if candidate.State == journal.Blocked {
			delivered, _, err := e.deliverInitialBlocked(ctx, n, job, candidate.Initial, comments, "")
			if err != nil {
				return err
			}
			candidate, err = job.UnrecordedNormalCompletion()
			if err != nil {
				return err
			}
			if !candidate.HasStart || !reflect.DeepEqual(candidate.Initial, delivered) {
				return errors.New("initial journal or start receipt changed during blocked status delivery")
			}
		} else {
			notice := pickTaskComment(comments, "initial", "")
			if notice != nil && notice.ID <= 0 {
				return errors.New("invalid stopped status comment ID")
			}
			body := initialStoppedStatus + initialDiagnosticStatus(job, candidate.Initial, "") + "\n\n" + taskStatusMarker("initial")
			if err := e.writeTaskStatus(ctx, n, notice, body, false); err != nil {
				return err
			}
		}
		// Status delivery can outlast the verified closure or idle worker inventory.
		if err := check(); err != nil {
			return err
		}
	}
	value, err := e.normalCompletionValue(n, candidate.Raw, proof)
	if err != nil {
		return err
	}
	if err := job.RecordNormalCompletion(value, candidate); err != nil {
		return err
	}
	e.Log("%s Issue #%s: verified normal-session completion by PR #%s", e.Repo, n, proof.PR)
	return nil
}

func (e Engine) normalCompletionValue(n github.Number, initial string, proof github.NormalCompletionEvidence) (string, error) {
	raw, err := json.Marshal(struct {
		Version int                             `json:"version"`
		Repo    string                          `json:"repo"`
		Issue   github.Number                   `json:"issue"`
		Journal string                          `json:"journal"`
		Proof   github.NormalCompletionEvidence `json:"proof"`
	}{1, e.Repo, n, eventDigest(initial), proof})
	return string(raw) + "\n", err
}

func (e Engine) normalCompletionReceipts(n github.Number, baseline []string, prs []github.Number) error {
	jobs := filepath.Join(e.State, "jobs", e.Repo)
	known := make(map[string]bool, len(prs))
	for _, pr := range prs {
		known[pr.String()] = true
		entries, err := os.ReadDir(filepath.Join(jobs, "pr-"+pr.String()))
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".merge") {
				return fmt.Errorf("PR #%s has a merge handoff", pr)
			}
			if entry.Name() == "repair-stop-adopt" {
				return fmt.Errorf("PR #%s has an unsettled repair stop handoff", pr)
			}
		}
	}
	entries, err := os.ReadDir(e.initialJob(n))
	if err != nil {
		return err
	}
	for _, closed := range baseline {
		pr, _, _ := strings.Cut(closed, "@")
		if !known[pr] {
			return fmt.Errorf("historical PR #%s is missing from the verified inventory", pr)
		}
	}
	for _, entry := range entries {
		name, repair := strings.CutPrefix(entry.Name(), "repair-")
		if !repair {
			continue
		}
		if !entry.Type().IsRegular() || strings.HasSuffix(name, ".tmp") {
			return fmt.Errorf("Issue #%s has unsettled repair state %s", n, entry.Name())
		}
		name = strings.TrimPrefix(name, "pass-")
		name = strings.TrimPrefix(name, "observed-")
		pr, _, _ := strings.Cut(name, ".")
		pr, _, _ = strings.Cut(pr, "-")
		if !known[pr] {
			return fmt.Errorf("Issue #%s has repair state outside the verified PR inventory", n)
		}
	}
	return nil
}
