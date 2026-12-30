package journal

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var canonicalInitial = regexp.MustCompile(`^[!-~]+( [!-~]+)*\n$`)
var canonicalCursor = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

type AbandonImplementation struct {
	ClosedAt string `json:"closedAt"`
	Head     string `json:"head"`
	Number   uint64 `json:"number"`
}
type AbandonTarget struct {
	Base            string                  `json:"base"`
	ClosedAt        string                  `json:"closedAt"`
	Implementations []AbandonImplementation `json:"implementations"`
	IssueID         string                  `json:"issueId"`
	PRs             []uint64                `json:"prs"`
}
type AbandonCommand struct {
	At     string `json:"at"`
	ID     uint64 `json:"id"`
	Node   string `json:"node"`
	Notice uint64 `json:"notice"`
}
type Abandonment struct {
	Command AbandonCommand `json:"command"`
	Issue   uint64         `json:"issue"`
	Journal string         `json:"journal"`
	Repo    string         `json:"repo"`
	Target  AbandonTarget  `json:"target"`
	Version int            `json:"version"`
}

// AbandonableInitial checks the journal and all issue-level receipts without
// changing them. A receipt that exists but cannot be read is not absence.
func (j *LockedJob) AbandonableInitial() (InitialRecord, string, error) {
	r, err := j.ReadInitial()
	if err != nil {
		return InitialRecord{}, "", err
	}
	if !canonicalInitial.MatchString(r.Raw) || !canonicalCursor.MatchString(r.Cursor) ||
		!(r.State == Blocked && len(strings.Fields(r.Raw)) >= 5 && r.Reason == PRClosed && r.Nonce != "" || r.State == Done && r.Attempts > 0) {
		return InitialRecord{}, "", ErrUnsupported
	}
	pending, err := j.dir.Exists("initial-completion-pending")
	if err != nil || pending {
		return InitialRecord{}, "", errors.Join(ErrUnsupported, err)
	}
	present, err := j.dir.Exists("initial-start")
	if err != nil {
		return InitialRecord{}, "", err
	}
	if present {
		receipt, err := j.dir.Read("initial-start", 65536)
		if err != nil || r.State != Done || receipt != fmt.Sprintf("%s %d -\n", strings.TrimSuffix(InitialName(), ".event"), r.Attempts) {
			return InitialRecord{}, "", errors.Join(ErrUnsupported, err)
		}
	}
	return r, fmt.Sprintf("%x", sha256.Sum256([]byte(r.Raw))), nil
}

func validTimestamp(s string) bool {
	t, err := time.Parse("2006-01-02T15:04:05Z", s)
	return err == nil && t.UTC().Format("2006-01-02T15:04:05Z") == s
}

// ReadAbandonment verifies the persisted receipt against a freshly normalized
// GitHub target. It does not re-read the consumed command, by design.
func (j *LockedJob) ReadAbandonment(repo string, issue uint64, target AbandonTarget) (Abandonment, error) {
	var a Abandonment
	raw, err := j.dir.Read("initial-abandoned", 65536)
	if err != nil {
		return a, err
	}
	r, digest, err := j.AbandonableInitial()
	if err != nil {
		return a, err
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&a); err != nil {
		return a, ErrUnsupported
	}
	canonical, err := canonicalAbandonment(a)
	if err != nil || canonical != raw {
		return a, ErrUnsupported
	}
	cursor, err := strconv.ParseUint(r.Cursor, 10, 64)
	if err != nil || a.Version != 1 || a.Repo != repo || a.Issue != issue || a.Journal != digest ||
		a.Command.ID == 0 || a.Command.ID > 9007199254740991 || a.Command.Notice == 0 ||
		a.Command.ID <= a.Command.Notice || a.Command.ID <= cursor || a.Command.Node == "" || !validTimestamp(a.Command.At) {
		return a, ErrUnsupported
	}
	if !validTimestamp(a.Target.ClosedAt) || a.Command.At <= a.Target.ClosedAt || len(a.Target.Implementations) == 0 ||
		a.Target.IssueID != target.IssueID || a.Target.Base != target.Base || len(a.Target.Implementations) != len(target.Implementations) || len(a.Target.PRs) != len(target.PRs) {
		return a, ErrUnsupported
	}
	for i, p := range a.Target.Implementations {
		q := target.Implementations[i]
		if !validTimestamp(p.ClosedAt) || a.Command.At <= p.ClosedAt || p.Number != q.Number || p.Head != q.Head {
			return a, ErrUnsupported
		}
	}
	for i, p := range a.Target.PRs {
		if p != target.PRs[i] {
			return a, ErrUnsupported
		}
	}
	return a, nil
}

// AbandonmentExists distinguishes missing markers from corrupt or dangling ones.
func (j *LockedJob) AbandonmentExists() (bool, error) { return j.dir.Exists("initial-abandoned") }

// CreateAbandonment preserves the journal and never replaces an existing marker.
func (j *LockedJob) CreateAbandonment(a Abandonment) error {
	_, digest, err := j.AbandonableInitial()
	if err != nil {
		return err
	}
	if a.Journal != digest {
		return ErrUnsupported
	}
	raw, err := canonicalAbandonment(a)
	if err != nil {
		return err
	}
	return j.dir.Create("initial-abandoned", raw)
}

func canonicalAbandonment(a Abandonment) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(a); err != nil {
		return "", err
	}
	return b.String(), nil
}
