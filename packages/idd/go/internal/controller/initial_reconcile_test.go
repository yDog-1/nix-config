package controller

import (
	"testing"

	"idd/internal/journal"
)

func TestDecideInitial(t *testing.T) {
	closed := "12@2025-01-01T00:00:00Z"
	tests := []struct {
		name     string
		record   journal.Initial
		snapshot *InitialObservation
		want     InitialDecision
		err      bool
	}{
		{"missing snapshot", journal.Initial{State: journal.Started}, nil, InitialDecision{}, true},
		{"blocked may retain status when offline", journal.Initial{State: journal.Blocked, Reason: journal.AttemptLimit}, nil, InitialDecision{}, false},
		{"closed block requires snapshot", journal.Initial{State: journal.Blocked, Reason: journal.PRClosed}, nil, InitialDecision{}, true},
		{"unowned", journal.Initial{State: journal.Started}, &InitialObservation{Implementation: "open"}, InitialDecision{}, true},
		{"open PR", journal.Initial{State: journal.Started}, &InitialObservation{Owned: true, Open: true, Implementation: "open"}, InitialDecision{Action: InitialMarkDone}, false},
		{"complete", journal.Initial{State: journal.Done}, &InitialObservation{Owned: true, Implementation: "complete"}, InitialDecision{Action: InitialMarkComplete}, false},
		{"interrupted precedes closure", journal.Initial{State: journal.Started, Attempts: 1}, &InitialObservation{Owned: true, Open: true, Implementation: "closed", ClosedPRs: []string{closed}}, InitialDecision{Action: InitialBlock, Reason: journal.WorkerInterrupted}, false},
		{"old closure ignored", journal.Initial{State: journal.Started, ClosedPRs: []string{closed}}, &InitialObservation{Owned: true, Open: true, Implementation: "closed", ClosedPRs: []string{closed}}, InitialDecision{}, false},
		{"missing closure list", journal.Initial{State: journal.Started}, &InitialObservation{Owned: true, Open: true, Implementation: "closed"}, InitialDecision{}, true},
		{"closed not planned", journal.Initial{State: journal.Blocked}, &InitialObservation{Owned: true, NotPlanned: true, Implementation: "closed"}, InitialDecision{Action: InitialConsiderAbandonment}, false},
		{"closed issue preserves record", journal.Initial{State: journal.Done}, &InitialObservation{Owned: true, Implementation: "closed"}, InitialDecision{}, false},
		{"unrecognized snapshot", journal.Initial{State: journal.Started}, &InitialObservation{Owned: true, Open: true, Implementation: "invalid"}, InitialDecision{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DecideInitial(tt.record, tt.snapshot)
			if got != tt.want || (err != nil) != tt.err {
				t.Fatalf("got %#v, %v; want %#v, error=%v", got, err, tt.want, tt.err)
			}
		})
	}
}
