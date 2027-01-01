package controller

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"idd/internal/github"
	"idd/internal/investigator"
	"idd/internal/statedir"
)

// Separate from implementation, review and investigation preflight state.
// A POST intent is made durable before making the external call. Only an
// observed receipt (or positive evidence of absence) settles that intent.
type reportJournal struct {
	Version       int                   `json:"version"`
	Pin           investigator.Approval `json:"approval"`
	IssueID       string                `json:"issue_id"`         // target node ID (legacy key)
	Target        string                `json:"target,omitempty"` // pinned conversation authorization fingerprint
	StartedAt     time.Time             `json:"started_at"`
	AttemptedAt   time.Time             `json:"attempted_at,omitempty"`
	Validation    string                `json:"validation,omitempty"`
	PostAttempts  uint64                `json:"post_attempts"`
	AbsentThrough uint64                `json:"confirmed_absent_through"`
	Receipt       string                `json:"receipt,omitempty"`
	CommentID     int64                 `json:"comment_id,omitempty"`
}

func (j *reportJournal) confirmAbsent() {
	j.AbsentThrough = j.PostAttempts
	j.Receipt = ""
}

func (j reportJournal) delivery() ReportDelivery {
	switch {
	case j.CommentID > 0:
		return ReportDelivered
	case j.PostAttempts > j.AbsentThrough:
		return ReportUncertain
	default:
		return ReportNotDelivered
	}
}

func lockReportJournal(state, repo string, n github.Number) (*statedir.Locked, string, error) {
	return lockPinnedReportJournal(state, repo, n, "", "", "")
}

func lockPinnedReportJournal(state, repo string, n github.Number, revision string, kind github.VerificationTarget, requestKey string) (*statedir.Locked, string, error) {
	dirName, prefix := "investigation-reports", ""
	if kind != "" {
		dirName, prefix = "verification-reports", string(kind)+"#"
	} else if revision != "" {
		prefix = "pr#"
	}
	dir := filepath.Join(state, dirName)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, "", err
	}
	// Persist the directory's entry before relying on any receipt in it.
	parent, err := os.Open(state)
	if err != nil {
		return nil, "", err
	}
	if err := errors.Join(parent.Sync(), parent.Close()); err != nil {
		return nil, "", err
	}
	// GitHub repository names are case-insensitive; share the lock even if
	// trusted configuration spells a repository in two different ways.
	stem := prefix + strings.ReplaceAll(strings.ToLower(repo), "/", "#") + "#" + n.String()
	lock, err := statedir.TryLock(dir, stem+".lock")
	if revision != "" {
		stem += "#" + revision
	}
	if requestKey != "" {
		stem += "#" + requestKey
	}
	return lock, stem + ".json", err
}

func readReportJournal(job *statedir.Locked, file string, pin investigator.Approval) (reportJournal, error) {
	raw, err := job.Read(file, 4096)
	if errors.Is(err, os.ErrNotExist) {
		return reportJournal{}, nil
	}
	if err != nil {
		return reportJournal{}, errReportState
	}
	var j reportJournal
	if err := json.Unmarshal([]byte(raw), &j); err != nil || !j.valid(pin) {
		return reportJournal{}, errReportState
	}
	// Refuse unexpected or ambiguous state (including duplicate JSON keys).
	if canonical, err := encodeReportJournal(j); err != nil || canonical != raw {
		return reportJournal{}, errReportState
	}
	return j, nil
}

func (j reportJournal) valid(pin investigator.Approval) bool {
	if j.Version != 1 || j.Pin != pin || len(j.IssueID) == 0 || len(j.IssueID) > 256 || j.StartedAt.IsZero() ||
		(j.Target != "" && !prDigestPattern.MatchString(j.Target)) ||
		j.AbsentThrough > j.PostAttempts || j.PostAttempts-j.AbsentThrough > 1 || j.CommentID < 0 ||
		(j.AttemptedAt.IsZero() && j.Validation != "") ||
		(j.Validation != "valid" && (j.PostAttempts != 0 || j.CommentID != 0)) {
		return false
	}
	if j.PostAttempts == j.AbsentThrough {
		if j.Receipt != "" || j.CommentID != 0 {
			return false
		}
	} else if _, err := hex.DecodeString(j.Receipt); err != nil || len(j.Receipt) != 32 || strings.ToLower(j.Receipt) != j.Receipt {
		// In particular, never adopt a pre-marker journal with an unresolved
		// or purportedly delivered intent. There is no safe correlation.
		return false
	}
	switch j.Validation {
	case "", "failed", "invalid", "valid", "environment-failure", "cancelled":
		return true
	}
	return false
}

func encodeReportJournal(j reportJournal) (string, error) {
	data, err := json.Marshal(j)
	return string(data) + "\n", err
}

func (j reportJournal) save(job *statedir.Locked, file string) error {
	data, err := encodeReportJournal(j)
	if err != nil || len(data) > 4096 || !j.valid(j.Pin) {
		return errReportState
	}
	return job.Replace(file, data)
}
