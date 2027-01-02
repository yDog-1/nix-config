package controller

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"idd/internal/journal"
)

type initialProcess string

const (
	processUnknown    initialProcess = "unobserved"
	processNotStarted initialProcess = "not-started"
	processZero       initialProcess = "exited-zero"
	processNonzero    initialProcess = "exited-nonzero"
	processSignaled   initialProcess = "externally-terminated"
)

func parseInitialProcess(line string) initialProcess {
	if line == "signaled\n" {
		return processSignaled
	}
	if raw, ok := strings.CutPrefix(line, "exited "); ok {
		value := strings.TrimSuffix(raw, "\n")
		if code, err := strconv.ParseUint(value, 10, 8); err == nil && line == fmt.Sprintf("exited %d\n", code) {
			if code == 0 {
				return processZero
			}
			return processNonzero
		}
	}
	return processUnknown
}

type initialPR string

const (
	prUnknown initialPR = "unverifiable"
	prAbsent  initialPR = "not-found"
	prFound   initialPR = "confirmed"
)

func observedInitialPR(r journal.Initial, s initialSnapshot) initialPR {
	if s.Owned == nil || !*s.Owned || s.HasPR == nil {
		return prUnknown
	}
	implementation, err := effectiveImplementation(r, s)
	if err != nil {
		return prUnknown
	}
	switch implementation {
	case "open", "merged", "complete", "closed":
		return prFound
	case "none":
		if !*s.HasPR {
			return prAbsent
		}
	}
	return prUnknown
}

const initialDiagnosticCurrent = "initial-diagnostic-current"

// Diagnostics are additive receipts, never inputs to dispatch, stop, or retry
// decisions. A new file per attempt preserves history across explicit retries
// (which reset the journal's attempt counter). Only the current receipt is read
// for publication. No content from the worker's stdout or stderr is recorded.
type initialDiagnostic struct {
	Attempts     int               `json:"attempt"`
	Retry        journal.RetryKind `json:"retry"`
	Stage        string            `json:"observed_stage"`
	Checkpoint   string            `json:"verified_checkpoint"`
	Process      initialProcess    `json:"process"`
	PRAtExit     initialPR         `json:"pr_at_exit"`
	ReconciledPR initialPR         `json:"reconciled_pr,omitempty"`
}

func (d initialDiagnostic) valid() bool {
	switch d.Stage {
	case "fetch", "prepare", "launch", "pi-exec", "unobserved":
	default:
		return false
	}
	if d.Checkpoint != "worktree-prepared" && d.Checkpoint != "none-verified" {
		return false
	}
	switch d.Process {
	case processUnknown, processNotStarted, processZero, processNonzero, processSignaled:
	default:
		return false
	}
	return (d.PRAtExit == prUnknown || d.PRAtExit == prFound || d.PRAtExit == prAbsent) &&
		(d.ReconciledPR == "" || d.ReconciledPR == prUnknown || d.ReconciledPR == prFound || d.ReconciledPR == prAbsent)
}

func newInitialDiagnostic(r journal.Initial) initialDiagnostic {
	return initialDiagnostic{Attempts: r.Attempts, Retry: r.Retry, Stage: "unobserved", Checkpoint: "none-verified", Process: processUnknown, PRAtExit: prUnknown}
}

func saveInitialDiagnostic(job *journal.LockedJob, id string, d initialDiagnostic) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return job.ReplaceReceipt("initial-diagnostic-"+id+".json", string(raw)+"\n")
}

func startInitialDiagnostic(job *journal.LockedJob, d initialDiagnostic) (string, error) {
	id := rand.Text()
	if err := saveInitialDiagnostic(job, id, d); err != nil {
		return "", err
	}
	return id, job.ReplaceReceipt(initialDiagnosticCurrent, id+"\n")
}

func readInitialDiagnostic(job *journal.LockedJob, r journal.Initial) (string, initialDiagnostic) {
	fallback := newInitialDiagnostic(r)
	id, err := job.ReadReceipt(initialDiagnosticCurrent, 64)
	id = strings.TrimSuffix(id, "\n")
	if err != nil || len(id) != 26 || strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" {
		return "", fallback
	}
	raw, err := job.ReadReceipt("initial-diagnostic-"+id+".json", 1024)
	var d initialDiagnostic
	if err != nil || json.Unmarshal([]byte(raw), &d) != nil || !d.valid() || d.Attempts != r.Attempts || d.Retry != r.Retry {
		return "", fallback
	}
	return id, d
}

// Reconciliation can verify a PR the worker could not see. Keep the exit-time
// outcome intact. An outage cannot erase a previously verified observation.
func (e Engine) recordInitialPR(job *journal.LockedJob, r journal.Initial, pr initialPR) {
	id, d := readInitialDiagnostic(job, r)
	if id == "" || pr == prUnknown || pr == d.ReconciledPR {
		return
	}
	d.ReconciledPR = pr
	if err := saveInitialDiagnostic(job, id, d); err != nil {
		e.Log("initial diagnostic: could not record PR observation")
	}
}

// Only validated enum values from a receipt and the normalized GitHub outcome
// reach the public status. Callers keep the existing status/blocked markers.
func initialDiagnosticStatus(job *journal.LockedJob, r journal.Initial, pr initialPR) string {
	if r.Attempts == 0 {
		return ""
	}
	_, d := readInitialDiagnostic(job, r)
	if pr == "" {
		pr = d.PRAtExit
		if d.ReconciledPR != "" {
			pr = d.ReconciledPR
		}
	}
	return fmt.Sprintf("\n\n- Piの終了状況: `%s`\n- 観測した工程: `%s`\n- 検証済みチェックポイント: `%s`\n- 対応PRの照合結果: `%s`", d.Process, d.Stage, d.Checkpoint, pr)
}
