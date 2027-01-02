package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strconv"

	"idd/internal/github"
	"idd/internal/journal"
)

// WriteInitial serializes a typed initial record using the shell journal format.
// The caller must hold the stable job lock, and the repo lock when changing a reservation.
func WriteInitial(job *journal.LockedJob, r journal.Initial) error {
	phase, nonce, delivery, parent, closed := "-", "-", "-", "-", "-"
	if r.State == journal.Started && r.Exited {
		phase = "exited"
	}
	if r.State == journal.Blocked {
		phase = string(r.Reason)
	}
	if r.Nonce != "" {
		nonce = r.Nonce
	}
	if r.NoticeSent {
		delivery = "sent"
	}
	if r.NoticeID != "" {
		if r.NoticeSent {
			return errors.New("conflicting notice delivery")
		}
		delivery = r.NoticeID
	}
	if r.Parent != "" {
		parent = r.Parent
	}
	if r.ClosedPRs != nil {
		b, err := json.Marshal(r.ClosedPRs)
		if err != nil {
			return err
		}
		closed = string(b)
	}
	cursor := r.Cursor
	if cursor == "" {
		cursor = "0"
	}
	retry := r.Retry
	if retry == "" {
		retry = journal.Ordinary
	}
	return job.WriteInitial(fmt.Sprintf("%d %s %s %s %s %s %s %s %s\n", r.Attempts, r.State, phase, nonce, delivery, cursor, parent, closed, retry))
}

// BlockInitial starts a new blocked generation while preserving attempt context.
func BlockInitial(job *journal.LockedJob, r journal.Initial, reason journal.StopReason) (journal.Initial, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return r, err
	}
	r.State, r.Reason, r.Nonce = journal.Blocked, reason, hex.EncodeToString(b[:])
	r.Exited, r.NoticeSent, r.NoticeID = false, false, ""
	return r, WriteInitial(job, r)
}

// FinishInitial records a confirmed associated PR, or a fresh blocked generation.
// A missing or unverifiable snapshot is never treated as evidence of absence.
func FinishInitial(job *journal.LockedJob, r journal.Initial, snapshot string) (journal.Initial, error) {
	s, err := parseInitialSnapshot(snapshot)
	if err == nil && *s.Owned && s.HasPR != nil {
		switch s.Implementation {
		case "open", "merged", "complete":
			r.State, r.Reason, r.Nonce, r.NoticeID, r.NoticeSent, r.Exited = journal.Done, "", "", "", false, false
			return r, WriteInitial(job, r)
		}
		observed, err := effectiveImplementation(r, s)
		if err == nil {
			if observed == "closed" {
				return BlockInitial(job, r, journal.PRClosed)
			}
			if observed == "none" {
				return BlockInitial(job, r, journal.NoAssociatedPR)
			}
		}
	}
	return BlockInitial(job, r, journal.GitHubUnavailable)
}

type initialSnapshot struct {
	Owned          *bool    `json:"owned"`
	Open           *bool    `json:"open"`
	HasPR          *bool    `json:"hasPR"`
	Eligible       *bool    `json:"eligible"`
	StateReason    *string  `json:"stateReason"`
	Implementation string   `json:"implementation"`
	ClosedPRs      []string `json:"closedImplementationPRs"`
}

func parseInitialSnapshot(raw string) (initialSnapshot, error) {
	var s initialSnapshot
	err := json.Unmarshal([]byte(raw), &s)
	if err != nil || s.Owned == nil || s.Open == nil || s.HasPR == nil || s.Eligible == nil || s.Implementation == "" {
		return s, errors.New("incomplete issue snapshot")
	}
	return s, nil
}
func effectiveImplementation(r journal.Initial, s initialSnapshot) (string, error) {
	if s.Implementation != "closed" {
		return s.Implementation, nil
	}
	if len(s.ClosedPRs) == 0 {
		return "", errors.New("missing closure list")
	}
	for _, x := range s.ClosedPRs {
		found := false
		for _, b := range r.ClosedPRs {
			if x == b {
				found = true
				break
			}
		}
		if !found {
			return "closed", nil
		}
	}
	return "none", nil
}
func (e Engine) initialJob(number github.Number) string {
	return filepath.Join(e.State, "jobs", e.Repo, "issue-"+number.String())
}
func initialExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
func (e Engine) initialSnapshot(ctx context.Context, n github.Number) (string, initialSnapshot, error) {
	raw, err := e.Legacy(ctx, "", "issue_snapshot", n.String())
	if err != nil {
		return "", initialSnapshot{}, err
	}
	s, err := parseInitialSnapshot(raw)
	return raw, s, err
}
func (e Engine) retryInitialLocked(ctx context.Context, n github.Number, job *journal.LockedJob, r journal.Initial, raw string, s initialSnapshot, cursor string) int {
	if !e.Enabled() {
		return 1
	}
	exists, err := initialExists(filepath.Join(e.initialJob(n), "initial-abandoned"))
	if err != nil || exists {
		return 1
	}
	parent := github.Number(0)
	if *s.Eligible {
		r.Parent = ""
	} else if r.Parent != "" {
		p, err := strconv.ParseInt(r.Parent, 10, 64)
		if err != nil {
			return 1
		}
		parent = github.Number(p)
	}
	if *s.HasPR || e.AuthorizeInitial(ctx, raw, n, parent) != 0 {
		return 1
	}
	_, rc := e.InitialSlot(ctx, n, n, true, 0)
	if rc != 0 {
		return rc
	}
	if s.ClosedPRs == nil {
		return 2
	}
	r.Attempts, r.State, r.Exited, r.Reason, r.Nonce, r.NoticeID, r.NoticeSent = 0, journal.Started, false, "", "", "", false
	r.Cursor, r.ClosedPRs, r.Retry = cursor, s.ClosedPRs, journal.Explicit
	if err := WriteInitial(job, r); err != nil {
		return 2
	}
	if err := removeInitialReceipt(e.initialJob(n), initialDiagnosticCurrent); err != nil {
		e.Log("initial diagnostic: could not clear previous attempt reference")
	}
	e.Log("%s Issue #%s scheduled for retry on the next poll", e.Repo, n)
	return 0
}

func (e Engine) RetryInitial(ctx context.Context, n github.Number) int {
	if !e.Enabled() || !github.ValidRepo(e.Repo) || !n.Valid() {
		return 1
	}
	repo, err := e.LockInitialRepo()
	if err != nil {
		return 1
	}
	defer repo.Close()
	exists, err := initialExists(filepath.Join(e.initialJob(n), "initial-abandoned"))
	if err != nil || exists {
		return 1
	}
	job, err := journal.OpenLockedJob(e.initialJob(n))
	if err != nil {
		return 1
	}
	defer job.Close()
	record, err := job.ReadInitial()
	if err != nil || record.State != journal.Blocked {
		return 1
	}
	raw, s, err := e.initialSnapshot(ctx, n)
	if err != nil {
		return 1
	}
	return e.retryInitialLocked(ctx, n, job, record.Initial, raw, s, record.Cursor)
}

func compareDecimal(a, b string) int {
	x, ok := new(big.Int).SetString(a, 10)
	if !ok {
		return -1
	}
	y, ok := new(big.Int).SetString(b, 10)
	if !ok {
		return 1
	}
	return x.Cmp(y)
}
func removeInitialReceipt(dir, name string) error {
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("invalid initial receipt")
	}
	return os.Remove(path)
}
func ensureInitialReceipt(dir, name string) error {
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		info, e := os.Lstat(path)
		if e != nil || !info.Mode().IsRegular() {
			return errors.New("invalid initial receipt")
		}
		return nil
	}
	if err != nil {
		return err
	}
	return f.Close()
}
