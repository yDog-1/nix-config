package controller

import (
	"errors"
	"slices"

	"idd/internal/journal"
)

// InitialObservation contains only facts from a complete, verified issue
// snapshot. ClosedPRs distinguishes an empty baseline from missing data.
type InitialObservation struct {
	Owned          bool
	Open           bool
	NotPlanned     bool
	Implementation string
	ClosedPRs      []string
}

type InitialAction uint8

const (
	InitialUnchanged InitialAction = iota
	InitialMarkDone
	InitialMarkComplete
	InitialBlock
	InitialConsiderAbandonment
)

type InitialDecision struct {
	Action InitialAction
	Reason journal.StopReason
}

var errInitialObservation = errors.New("incomplete or untrusted initial issue snapshot")

// DecideInitial is side-effect-free. The caller must hold repository and job
// locks, check abandonment first, and persist receipts in the same order as the
// shell controller. A nil snapshot means the GitHub read failed; callers must
// separately publish the confirmation-wait status when appropriate.
func DecideInitial(r journal.Initial, s *InitialObservation) (InitialDecision, error) {
	if r.State == journal.Complete {
		return InitialDecision{}, nil
	}
	if s == nil {
		if r.State == journal.Blocked && r.Reason != journal.PRClosed {
			return InitialDecision{}, nil
		}
		return InitialDecision{}, errInitialObservation
	}
	if !s.Owned {
		return InitialDecision{}, errInitialObservation
	}
	if !s.Open && (s.Implementation == "closed" || s.NotPlanned) {
		if s.NotPlanned {
			return InitialDecision{Action: InitialConsiderAbandonment}, nil
		}
		return InitialDecision{}, nil
	}
	implementation := s.Implementation
	if implementation == "closed" {
		if len(s.ClosedPRs) == 0 {
			return InitialDecision{}, errInitialObservation
		}
		implementation = "none"
		for _, closure := range s.ClosedPRs {
			if !slices.Contains(r.ClosedPRs, closure) {
				implementation = "closed"
				break
			}
		}
	}
	switch implementation {
	case "open", "merged":
		if r.State != journal.Done {
			return InitialDecision{Action: InitialMarkDone}, nil
		}
	case "complete":
		return InitialDecision{Action: InitialMarkComplete}, nil
	case "closed", "none":
		if r.State == journal.Done {
			reason := journal.PRClosed
			if implementation == "none" {
				reason = journal.GitHubUnavailable
			}
			return InitialDecision{Action: InitialBlock, Reason: reason}, nil
		}
		if r.State == journal.Started && (implementation == "closed" || (r.Attempts > 0 && (r.Attempts == journal.InitialAttempts || !r.Exited))) {
			reason := journal.WorkerInterrupted
			if r.Attempts > 0 && !r.Exited {
				reason = journal.WorkerInterrupted
			} else if implementation == "closed" {
				reason = journal.PRClosed
			} else if r.Attempts == journal.InitialAttempts {
				reason = journal.AttemptLimit
			}
			return InitialDecision{Action: InitialBlock, Reason: reason}, nil
		}
	default:
		return InitialDecision{}, errInitialObservation
	}
	return InitialDecision{}, nil
}
