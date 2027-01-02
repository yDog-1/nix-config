package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"idd/internal/github"
	"idd/internal/journal"
	"idd/internal/statedir"
)

const initialStoppedStatus = "**自動初回実装: 停止（実行終了、結果未確認）**"

func (e Engine) ReconcileInitial(ctx context.Context) int {
	if !e.Enabled() {
		return 0
	}
	if !github.ValidRepo(e.Repo) {
		return 1
	}
	repo, err := e.LockInitialRepo()
	if errors.Is(err, statedir.ErrBusy) {
		return 0
	}
	if err != nil {
		return 1
	}
	defer repo.Close()
	dirs, err := os.ReadDir(filepath.Join(e.State, "jobs", e.Repo))
	if err != nil {
		return 1
	}
	failed := 0
	for _, dir := range dirs {
		if !strings.HasPrefix(dir.Name(), "issue-") {
			continue
		}
		numberText := strings.TrimPrefix(dir.Name(), "issue-")
		x, err := strconv.ParseInt(numberText, 10, 64)
		n := github.Number(x)
		if err != nil || !n.Valid() || n.String() != numberText {
			continue
		}
		if err := e.reconcileOneInitial(ctx, n); err != nil {
			e.Log("%s Issue #%s: reconciliation deferred: %v", e.Repo, n, err)
			failed = 1
		}
	}
	return failed
}

func (e Engine) reconcileOneInitial(ctx context.Context, n github.Number) error {
	dir := e.initialJob(n)
	abandoned, err := initialExists(filepath.Join(dir, "initial-abandoned"))
	if err != nil {
		return err
	}
	event, err := initialExists(filepath.Join(dir, journal.InitialName()))
	if err != nil {
		return err
	}
	if !event && !abandoned {
		return nil
	}
	job, err := journal.OpenLockedJob(dir)
	if errors.Is(err, statedir.ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer job.Close()
	abandoned, err = initialExists(filepath.Join(dir, "initial-abandoned"))
	if err != nil {
		return err
	}
	normal, err := initialExists(filepath.Join(dir, journal.NormalCompletionName))
	if err != nil {
		return err
	}
	if abandoned {
		if normal {
			return errors.New("conflicting abandonment and normal completion records")
		}
		return e.PublishAbandoned(ctx, n, job)
	}
	rec, err := job.ReadInitial()
	if err != nil {
		return err
	}
	r := rec.Initial
	implementation := "unknown"
	var pr initialPR
	if r.State != journal.Complete {
		_, s, snapshotErr := e.initialSnapshot(ctx, n)
		if snapshotErr != nil {
			// A blocked notice can still be delivered during a snapshot outage.
			// Do not present a historical PR observation as the current lookup.
			pr = prUnknown
			if normal {
				return fmt.Errorf("normal-session completion: %w", snapshotErr)
			}
			if r.State != journal.Blocked {
				if r.Attempts > 0 {
					message := "**自動初回実装: GitHubで実行結果の確認待ち**" + initialDiagnosticStatus(job, r, pr)
					if err := e.publishStatus(ctx, n, "initial", message, "", statusCreate, "", false); err != nil {
						return err
					}
				}
				return snapshotErr
			}
			if r.Reason == journal.PRClosed {
				return snapshotErr
			}
		} else {
			if !*s.Owned {
				return errors.New("issue owner not verified")
			}
			if r.State != journal.Done && !*s.Open && s.StateReason != nil && *s.StateReason == "COMPLETED" &&
				(s.Implementation == "none" || s.Implementation == "closed") {
				if err := e.reconcileNormalCompletion(ctx, n, job); err != nil {
					e.Log("%s Issue #%s: normal-session completion deferred: %v", e.Repo, n, err)
				}
				return nil
			}
			if normal {
				return errors.New("issue snapshot conflicts with recorded normal-session completion")
			}
			if !*s.Open && (s.Implementation == "closed" || (s.StateReason != nil && *s.StateReason == "NOT_PLANNED")) {
				if s.StateReason != nil && *s.StateReason == "NOT_PLANNED" {
					return e.ReconcileAbandonment(ctx, n, job)
				}
				return nil
			}
			implementation, err = effectiveImplementation(r, s)
			if err != nil {
				return err
			}
			pr = observedInitialPR(r, s)
			e.recordInitialPR(job, r, pr)
			obs := &InitialObservation{Owned: true, Open: *s.Open, Implementation: s.Implementation, ClosedPRs: s.ClosedPRs}
			decision, err := DecideInitial(r, obs)
			if err != nil {
				return err
			}
			switch decision.Action {
			case InitialMarkComplete:
				if err = ensureInitialReceipt(dir, "initial-completion-pending"); err != nil {
					return err
				}
				fallthrough
			case InitialMarkDone:
				next := journal.Done
				if decision.Action == InitialMarkComplete {
					next = journal.Complete
				}
				if r.State != next {
					r.State, r.Reason, r.Nonce, r.NoticeID, r.NoticeSent, r.Exited = next, "", "", "", false, false
					if err = WriteInitial(job, r); err != nil {
						return err
					}
				}
			case InitialBlock:
				r, err = BlockInitial(job, r, decision.Reason)
				if err != nil {
					return err
				}
			case InitialConsiderAbandonment:
				return e.ReconcileAbandonment(ctx, n, job)
			}
		}
	}
	if normal {
		return errors.New("initial journal conflicts with recorded normal-session completion")
	}
	if r.State == journal.Blocked {
		return e.reconcileInitialBlocked(ctx, n, job, r, pr)
	}
	var message string
	switch r.State {
	case journal.Complete:
		exists, err := initialExists(filepath.Join(dir, "initial-completion-pending"))
		if err != nil || !exists {
			return err
		}
		message = "**自動初回実装: 完了**\n\n既定ブランチへのPRのマージとIssueの完了を確認しました。"
	case journal.Done:
		if implementation == "open" {
			message = "**自動初回実装: PRのマージ待ち**"
		} else {
			message = "**自動初回実装: マージとIssue完了の照合待ち**"
		}
	case journal.Started:
		exists, err := initialExists(filepath.Join(dir, "initial-start"))
		if err != nil || !exists {
			return err
		}
		message = initialStoppedStatus
	default:
		return errors.New("unsupported initial state")
	}
	if err = e.publishStatus(ctx, n, "initial", message+initialDiagnosticStatus(job, r, pr), "", statusCreate, "", false); err != nil {
		return err
	}
	if err = removeInitialReceipt(dir, "initial-start"); err != nil {
		return err
	}
	return removeInitialReceipt(dir, "initial-completion-pending")
}

var errInitialNoticeUnconfirmed = errors.New("stopped status comment does not match the journal notice")

// deliverInitialBlocked only settles notice metadata. Receipt removal and
// command processing are separate so normal completion cannot rearm a worker.
func (e Engine) deliverInitialBlocked(ctx context.Context, n github.Number, job *journal.LockedJob, r journal.Initial, comments []taskComment, pr initialPR) (journal.Initial, *taskComment, error) {
	var message string
	switch r.Reason {
	case journal.AttemptLimit:
		message = "初回実装が試行上限に達したため停止しました。"
	case journal.NoAssociatedPR:
		message = "初回実装を停止しました。対応するPRがまだありません。"
		if pr == prUnknown {
			message = "初回実装の終了時点で対応するPRが確認されなかったため停止しました。"
		}
	case journal.PRClosed:
		message = "対応する実装PRがマージされずに終了したため停止しました。"
	case journal.WorkerInterrupted:
		message = "初回実装のワーカーが結果を記録せず終了したため停止しました。"
	case journal.GitHubUnavailable:
		message = "初回実装を停止しました。GitHubで対応PRの有無を確認できませんでした。"
	default:
		return r, nil, errors.New("unsupported initial stop reason")
	}
	marker := ""
	if r.Nonce != "" {
		marker = "<!-- issue-dev:blocked:" + r.Nonce + " -->"
	}
	notice := pickTaskComment(comments, "initial", marker)
	found := false
	if notice != nil && marker != "" {
		for _, line := range strings.Split(notice.Body, "\n") {
			if line == marker {
				found = true
				break
			}
		}
	}
	if !found {
		if r.NoticeSent || r.NoticeID != "" {
			return r, nil, errInitialNoticeUnconfirmed
		}
		cursor := r.Cursor
		if cursor == "" {
			cursor = "0"
		}
		for _, c := range comments {
			if c.ID <= 0 {
				return r, nil, errors.New("invalid comment ID")
			}
			id := strconv.FormatInt(c.ID, 10)
			if compareDecimal(id, cursor) > 0 {
				cursor = id
			}
		}
		if r.Nonce == "" {
			var err error
			r.Cursor = cursor
			r, err = BlockInitial(job, r, r.Reason)
			if err != nil {
				return r, nil, err
			}
			marker = "<!-- issue-dev:blocked:" + r.Nonce + " -->"
		} else if r.Cursor != cursor {
			r.Cursor = cursor
			if err := WriteInitial(job, r); err != nil {
				return r, nil, err
			}
		}
		message += initialDiagnosticStatus(job, r, pr)
		message += "\n\nIssueがOpenで着手許可（`agent:ready` または親Issueの承認）があり、対応PRがなければ、新しいコメントの先頭行に `/agent retry` と書いて再開できます。"
		if err := e.writeTaskStatus(ctx, n, notice, message+"\n\n"+marker+"\n"+taskStatusMarker("initial"), false); err != nil {
			return r, nil, err
		}
		r.NoticeSent = true
		return r, nil, WriteInitial(job, r)
	}
	if notice.ID <= 0 {
		return r, nil, errors.New("invalid notice ID")
	}
	noticeID := strconv.FormatInt(notice.ID, 10)
	if r.NoticeID == "" {
		r.NoticeSent = false
		r.NoticeID = noticeID
		return r, notice, WriteInitial(job, r)
	}
	if r.NoticeID != noticeID {
		return r, nil, errInitialNoticeUnconfirmed
	}
	return r, notice, nil
}

func (e Engine) reconcileInitialBlocked(ctx context.Context, n github.Number, job *journal.LockedJob, r journal.Initial, pr initialPR) error {
	comments, err := e.readTaskComments(ctx, n, false)
	if err != nil {
		return err
	}
	r, notice, err := e.deliverInitialBlocked(ctx, n, job, r, comments, pr)
	if errors.Is(err, errInitialNoticeUnconfirmed) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := removeInitialReceipt(e.initialJob(n), "initial-start"); err != nil || notice == nil {
		return err
	}
	noticeID := r.NoticeID
	command := ""
	for _, c := range comments {
		if c.ID <= 0 || c.User == nil || c.User.Type != "User" || !strings.EqualFold(c.User.Login, "ydog-1") {
			continue
		}
		created, err := time.Parse(time.RFC3339, c.CreatedAt)
		if err != nil || created.UTC().Format(time.RFC3339) != c.CreatedAt {
			continue
		}
		updated, err := time.Parse(time.RFC3339, notice.UpdatedAt)
		if err != nil || updated.UTC().Format(time.RFC3339) != notice.UpdatedAt {
			return errors.New("invalid notice timestamp")
		}
		id := strconv.FormatInt(c.ID, 10)
		first, _, _ := strings.Cut(c.Body, "\n")
		first = strings.TrimSuffix(first, "\r")
		if compareDecimal(id, noticeID) > 0 && compareDecimal(id, r.Cursor) > 0 && c.CreatedAt >= notice.UpdatedAt && c.CreatedAt == c.UpdatedAt && first == "/agent retry" && (command == "" || compareDecimal(id, command) > 0) {
			command = id
		}
	}
	if command == "" {
		return nil
	}
	raw, s, err := e.initialSnapshot(ctx, n)
	if err != nil {
		return err
	}
	rc := e.retryInitialLocked(ctx, n, job, r, raw, s, command)
	if rc == 2 {
		return fmt.Errorf("retry authorization or slot unavailable")
	}
	return nil
}
