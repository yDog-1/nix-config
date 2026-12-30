// Package journal implements the on-disk protocol shared with the reference idd.
package journal

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const InitialAttempts = 3

var (
	initialName   = fmt.Sprintf("%x.event", sha256.Sum256([]byte("initial")))
	initialLine   = regexp.MustCompile(`^[\t -~]+\n$`)
	issueNumber   = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)
	decimal       = regexp.MustCompile(`^[0-9]+$`)
	commentID     = regexp.MustCompile(`^[1-9][0-9]*$`)
	blockedNonce  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	closedPRValue = `"[1-9][0-9]{0,9}@[0-9]{4}(-[0-9]{2}){2}T[0-9]{2}(:[0-9]{2}){2}Z"`
	closedPRList  = regexp.MustCompile(`^\[(|` + closedPRValue + `(,` + closedPRValue + `)*)\]$`)

	// ErrUnsupported means a record exists but cannot be used as authorization.
	// Callers must not treat it as a missing record.
	ErrUnsupported = errors.New("unsupported initial journal")
)

type InitialState string

const (
	Started  InitialState = "started"
	Blocked  InitialState = "blocked"
	Done     InitialState = "done"
	Complete InitialState = "complete"
)

type StopReason string

const (
	AttemptLimit      StopReason = "attempt-limit"
	NoAssociatedPR    StopReason = "no-associated-pr"
	PRClosed          StopReason = "pr-closed"
	WorkerInterrupted StopReason = "worker-interrupted"
	GitHubUnavailable StopReason = "github-unavailable"
)

type RetryKind string

const (
	Ordinary RetryKind = "ordinary"
	Explicit RetryKind = "explicit"
)

// Initial is the semantic value of a single record. A nil ClosedPRs means no
// baseline was recorded, unlike [] which records a positively empty baseline.
// Cursor and NoticeID retain decimal text (not a float or an integer of fixed
// width). NoticeID is empty for an unconfirmed notice, including NoticeSent.
type Initial struct {
	Attempts   int
	State      InitialState
	Exited     bool
	Reason     StopReason
	Nonce      string
	NoticeSent bool
	NoticeID   string
	Cursor     string
	Parent     string
	ClosedPRs  []string
	Retry      RetryKind
}

// InitialRecord preserves the exact bytes. Among other uses, a v1 abandonment
// marker binds to the digest of those bytes, not to a reserialized Initial.
type InitialRecord struct {
	Initial
	Raw string
}

func DecodeInitial(raw string) (InitialRecord, error) {
	invalid := func(field string) (InitialRecord, error) {
		return InitialRecord{}, fmt.Errorf("%w: %s", ErrUnsupported, field)
	}
	if !initialLine.MatchString(raw) {
		return invalid("expected a single terminated ASCII record")
	}
	fields := strings.Fields(raw)
	if len(fields) < 2 || len(fields) > 9 {
		return invalid("invalid field count")
	}
	// Older records omitted trailing fields. They do not imply an explicit
	// retry, a confirmed exit, or a closure baseline.
	values := [9]string{"", "", "-", "-", "-", "0", "-", "-", string(Ordinary)}
	copy(values[:], fields)
	count, err := strconv.Atoi(values[0])
	if err != nil || len(values[0]) != 1 || count < 0 || count > InitialAttempts {
		return invalid("invalid attempt count")
	}
	r := Initial{Attempts: count, State: InitialState(values[1]), Cursor: values[5], Retry: RetryKind(values[8])}
	switch r.State {
	case Started:
		if values[2] != "-" && values[2] != "exited" {
			return invalid("unknown start phase")
		}
		r.Exited = values[2] == "exited"
	case Blocked:
		r.Reason = StopReason(values[2])
		switch r.Reason {
		case AttemptLimit, NoAssociatedPR, PRClosed, WorkerInterrupted, GitHubUnavailable:
		default:
			return invalid("unknown stop reason")
		}
	case Done, Complete:
		if values[2] != "-" {
			return invalid("unknown terminal phase")
		}
	default:
		return invalid("unknown state")
	}
	if values[3] != "-" {
		if r.State != Blocked || !blockedNonce.MatchString(values[3]) {
			return invalid("invalid stop nonce")
		}
		r.Nonce = values[3]
	}
	if values[4] != "-" {
		if r.State != Blocked || r.Nonce == "" {
			return invalid("notice without a blocked generation")
		}
		switch {
		case values[4] == "sent":
			r.NoticeSent = true
		case commentID.MatchString(values[4]):
			r.NoticeID = values[4]
		default:
			return invalid("invalid notice delivery")
		}
	}
	if !decimal.MatchString(r.Cursor) {
		return invalid("invalid comment cursor")
	}
	if values[6] != "-" {
		if !issueNumber.MatchString(values[6]) {
			return invalid("invalid parent number")
		}
		r.Parent = values[6]
	}
	if values[7] != "-" {
		if !closedPRList.MatchString(values[7]) || json.Unmarshal([]byte(values[7]), &r.ClosedPRs) != nil {
			return invalid("invalid closed-PR baseline")
		}
	}
	if r.Retry != Ordinary && (r.Retry != Explicit || r.ClosedPRs == nil) {
		return invalid("invalid retry kind or missing explicit retry baseline")
	}
	return InitialRecord{Initial: r, Raw: raw}, nil
}

// InitialName returns the existing per-Issue journal basename. Lock paths are
// deliberately separate from event paths, which are atomically replaced.
func InitialName() string { return initialName }
