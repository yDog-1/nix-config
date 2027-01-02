package controller

import (
	"context"
	"maps"
	"slices"
	"strings"

	"idd/internal/github"
	"idd/internal/journal"
)

const DiagnosisVersion = 1

type DiagnosisTarget struct {
	Repo  string
	Issue github.Number
}

type DiagnosisValue string

const (
	DiagnosisUnknown     DiagnosisValue = "unknown"
	DiagnosisDeferred    DiagnosisValue = "deferred"
	DiagnosisConfirmed   DiagnosisValue = "confirmed"
	DiagnosisNotFound    DiagnosisValue = "not-found"
	DiagnosisAvailable   DiagnosisValue = "available"
	DiagnosisUnavailable DiagnosisValue = "unavailable"
	DiagnosisEnabled     DiagnosisValue = "enabled"
	DiagnosisDisabled    DiagnosisValue = "disabled"
	DiagnosisCompatible  DiagnosisValue = "compatible"
	DiagnosisMismatch    DiagnosisValue = "generation-mismatch"
	DiagnosisLegacy      DiagnosisValue = "legacy-or-unenrolled"
	DiagnosisMissing     DiagnosisValue = "missing"
	DiagnosisUnsupported DiagnosisValue = "unsupported"
	DiagnosisPending     DiagnosisValue = "pending"
	DiagnosisNoneSeen    DiagnosisValue = "none-observed"
	DiagnosisLive        DiagnosisValue = "live"
	DiagnosisUncertain   DiagnosisValue = "uncertain"
	DiagnosisBlocked     DiagnosisValue = "blocked"
	DiagnosisReserved    DiagnosisValue = "reservation-recorded"
)

type DiagnosisReason string

const (
	diagnosisInvalidTarget   DiagnosisReason = "invalid-target"
	diagnosisObservationLost DiagnosisReason = "observation-unavailable"
	diagnosisChanged         DiagnosisReason = "snapshot-changed"
	diagnosisConflict        DiagnosisReason = "snapshot-conflict"
	diagnosisLegacy          DiagnosisReason = "legacy-or-unenrolled"
	diagnosisSchemaMissing   DiagnosisReason = "schema-missing"
	diagnosisSchemaInvalid   DiagnosisReason = "schema-unsupported"
	diagnosisOtherGeneration DiagnosisReason = "generation-mismatch"
	diagnosisMissingEvent    DiagnosisReason = "initial-event-missing"
	diagnosisInvalidEvent    DiagnosisReason = "initial-event-unsupported"
	diagnosisMissingAttempt  DiagnosisReason = "attempt-evidence-unavailable"
	diagnosisUnsettled       DiagnosisReason = "execution-record-present"
	diagnosisWorkerUncertain DiagnosisReason = "worker-not-verified"
	diagnosisRemoteUnknown   DiagnosisReason = "remote-evidence-incomplete"
	diagnosisLocalUnknown    DiagnosisReason = "local-execution-unknown"
	diagnosisControllerDown  DiagnosisReason = "controller-unavailable"
	diagnosisOperatorOff     DiagnosisReason = "operator-disabled"
)

// Diagnosis is a redacted display contract, not a recovery decision. Results
// produced by Diagnose contain only bounded codes, never source strings.
type Diagnosis struct {
	Version          int                `json:"version"`
	Issue            github.Number      `json:"issue"`
	Observation      DiagnosisValue     `json:"observation"`
	ProcessExit      DiagnosisValue     `json:"process_exit"`
	Checkpoint       DiagnosisValue     `json:"implementation_checkpoint"`
	ManagedPRAtExit  DiagnosisValue     `json:"managed_pr_at_exit"`
	ManagedPR        DiagnosisValue     `json:"managed_pr"`
	NormalCompletion DiagnosisValue     `json:"normal_session_completion"`
	ExecutionRecords DiagnosisValue     `json:"execution_records"`
	Worker           DiagnosisValue     `json:"worker"`
	Reservation      DiagnosisValue     `json:"reservation"`
	Blocker          journal.StopReason `json:"blocker,omitempty"`
	Controller       DiagnosisValue     `json:"controller_availability"`
	OperatorSwitch   DiagnosisValue     `json:"operator_switch"`
	Schema           DiagnosisValue     `json:"schema"`
	Generation       DiagnosisValue     `json:"generation"`
	Reasons          []DiagnosisReason  `json:"reasons"`
}

// DiagnosisEvidence is private input, not serializable output. A read-only
// source must bind observations to this exact target and put any independently
// verified revision/identity for its facts in Revision (never an access token).
// A missing/incomplete lookup is Unknown, not NotFound. Normal must come from
// the independent normal-completion verifier, not a merge or closure alone.
// A live worker result requires a verified exact-target worker observation, not a PID,
// a lock by itself, or the mere presence of a start receipt.
type DiagnosisEvidence struct {
	Target          DiagnosisTarget
	Revision        string
	ManagedPR       DiagnosisValue
	ManagedPRNumber github.Number
	Normal          *github.NormalCompletionEvidence
	Worker          DiagnosisValue
	Controller      DiagnosisValue
}

type DiagnosisSource func(context.Context, DiagnosisTarget) (DiagnosisEvidence, error)

func (e DiagnosisEvidence) equal(other DiagnosisEvidence) bool {
	return e.Target == other.Target && e.Revision == other.Revision && e.ManagedPR == other.ManagedPR &&
		e.ManagedPRNumber == other.ManagedPRNumber && e.Worker == other.Worker && e.Controller == other.Controller &&
		(e.Normal == nil && other.Normal == nil || e.Normal != nil && other.Normal != nil && e.Normal.Equal(*other.Normal))
}

func (e DiagnosisEvidence) valid(t DiagnosisTarget) bool {
	if e.Target != t || !slices.Contains([]DiagnosisValue{"", DiagnosisUnknown, DiagnosisConfirmed, DiagnosisNotFound}, e.ManagedPR) ||
		!slices.Contains([]DiagnosisValue{"", DiagnosisUnknown, DiagnosisLive, DiagnosisUncertain}, e.Worker) ||
		!slices.Contains([]DiagnosisValue{"", DiagnosisUnknown, DiagnosisAvailable, DiagnosisUnavailable}, e.Controller) ||
		(e.ManagedPR == DiagnosisConfirmed && !e.ManagedPRNumber.Valid()) || (e.ManagedPR != DiagnosisConfirmed && e.ManagedPRNumber != 0) {
		return false
	}
	if e.Revision == "" && (e.ManagedPR == DiagnosisConfirmed || e.ManagedPR == DiagnosisNotFound || e.Normal != nil || e.Worker == DiagnosisLive) {
		return false
	}
	if p := e.Normal; p != nil {
		if !strings.EqualFold(p.Revision.Repository, t.Repo) || p.Revision.Issue != t.Issue || p.IssueID == "" || p.PRID == "" || !p.PR.Valid() ||
			p.MergeOID == "" || p.Revision.RepositoryID == "" || p.Revision.ClosureEventID == "" || p.Revision.MergedAt.IsZero() ||
			len(p.RelatedPRs) > 200 || len(p.RelatedPRIdentities) != len(p.RelatedPRs) {
			return false
		}
		ids := make(map[github.Number]string, len(p.RelatedPRs))
		for i, n := range p.RelatedPRs {
			id := p.RelatedPRIdentities[i]
			if !n.Valid() || id.Number != n || id.ID == "" || ids[n] != "" {
				return false
			}
			ids[n] = id.ID
		}
		return ids[p.PR] == p.PRID && (e.ManagedPR != DiagnosisConfirmed || (p.PR != e.ManagedPRNumber && ids[e.ManagedPRNumber] != ""))
	}
	return true
}

func (e DiagnosisEvidence) clone() DiagnosisEvidence {
	if e.Normal != nil {
		p := *e.Normal
		p.RelatedPRs = slices.Clone(p.RelatedPRs)
		p.RelatedPRIdentities = slices.Clone(p.RelatedPRIdentities)
		e.Normal = &p
	}
	return e
}

func unknownDiagnosis(issue github.Number) Diagnosis {
	return Diagnosis{
		Version: DiagnosisVersion, Issue: issue, Observation: DiagnosisDeferred,
		ProcessExit: DiagnosisUnknown, Checkpoint: DiagnosisUnknown, ManagedPRAtExit: DiagnosisUnknown, ManagedPR: DiagnosisUnknown,
		NormalCompletion: DiagnosisUnknown, ExecutionRecords: DiagnosisUnknown, Worker: DiagnosisUnknown, Reservation: DiagnosisUnknown,
		Controller: DiagnosisUnknown, OperatorSwitch: DiagnosisUnknown, Schema: DiagnosisUnknown, Generation: DiagnosisUnknown, Reasons: []DiagnosisReason{},
	}
}

func (r Diagnosis) deferWith(why DiagnosisReason) Diagnosis {
	r.Reasons = append(r.Reasons, why)
	return r
}

// Diagnose samples only against an already-authorized Engine repository. It
// never invokes the Engine's adapter, scheduler, or reconciliation. root is
// the independently known controller generation (empty if unavailable).
func (e Engine) Diagnose(ctx context.Context, t DiagnosisTarget, root string, source DiagnosisSource) Diagnosis {
	r := unknownDiagnosis(0)
	if e.Repo != t.Repo || !github.ValidRepo(e.Repo) || !t.Issue.Valid() || e.State == "" {
		return r.deferWith(diagnosisInvalidTarget)
	}
	r.Issue = t.Issue
	if source == nil {
		source = func(_ context.Context, t DiagnosisTarget) (DiagnosisEvidence, error) {
			return DiagnosisEvidence{Target: t}, nil
		}
	}
	a, err := source(ctx, t)
	if err != nil || ctx.Err() != nil {
		return r.deferWith(diagnosisObservationLost)
	}
	if !a.valid(t) {
		return r.deferWith(diagnosisConflict)
	}
	a = a.clone()
	before := e.observeDiagnosis(t, root, a)
	b, err := source(ctx, t)
	if err != nil || ctx.Err() != nil {
		return r.deferWith(diagnosisObservationLost)
	}
	if !b.valid(t) {
		return r.deferWith(diagnosisConflict)
	}
	if !a.equal(b) {
		return r.deferWith(diagnosisChanged)
	}
	after := e.observeDiagnosis(t, root, a)
	if ctx.Err() != nil {
		return r.deferWith(diagnosisObservationLost)
	}
	return finishDiagnosis(r, before, after, a)
}

func finishDiagnosis(r Diagnosis, before, after diagnosisLocal, evidence DiagnosisEvidence) Diagnosis {
	if before.changed || after.changed {
		return r.deferWith(diagnosisChanged)
	}
	if before.readError || after.readError {
		return r.deferWith(diagnosisObservationLost)
	}
	if before.inventory != after.inventory || before.pending != after.pending || !maps.Equal(before.stamps, after.stamps) {
		return r.deferWith(diagnosisChanged)
	}
	if before.conflict || after.conflict {
		return r.deferWith(diagnosisConflict)
	}
	return evaluateDiagnosis(r, after, evidence)
}

func evaluateDiagnosis(r Diagnosis, l diagnosisLocal, e DiagnosisEvidence) Diagnosis {
	r.Observation = DiagnosisConfirmed
	r.Schema, r.Generation, r.OperatorSwitch = l.schema, l.generation, l.operator
	add := func(why DiagnosisReason) { r.Reasons = append(r.Reasons, why) }
	switch l.schema {
	case DiagnosisMissing:
		add(diagnosisSchemaMissing)
	case DiagnosisLegacy:
		add(diagnosisLegacy)
	case DiagnosisUnsupported:
		add(diagnosisSchemaInvalid)
	}
	if l.generation == DiagnosisMismatch {
		add(diagnosisOtherGeneration)
	}
	if e.Controller != "" {
		r.Controller = e.Controller
	}
	if r.Controller == DiagnosisUnavailable {
		add(diagnosisControllerDown)
	}
	if r.OperatorSwitch == DiagnosisDisabled {
		add(diagnosisOperatorOff)
	}
	if e.ManagedPR != "" {
		r.ManagedPR = e.ManagedPR
	}
	if e.Normal != nil {
		r.NormalCompletion = DiagnosisConfirmed
	}
	if r.ManagedPR == DiagnosisUnknown || r.NormalCompletion == DiagnosisUnknown {
		add(diagnosisRemoteUnknown)
	}
	if l.schema != DiagnosisCompatible {
		r.Observation = DiagnosisDeferred
		return r
	}
	if !l.event {
		r.Observation = DiagnosisDeferred
		add(diagnosisMissingEvent)
	} else if l.eventInvalid {
		r.Observation = DiagnosisDeferred
		add(diagnosisInvalidEvent)
	} else {
		if l.diagnostic != nil {
			d := l.diagnostic // validated by the existing attempt receipt parser
			if d.Process != processUnknown {
				r.ProcessExit = DiagnosisValue(d.Process)
			}
			r.Checkpoint = DiagnosisValue(d.Checkpoint)
			if d.PRAtExit != prUnknown {
				r.ManagedPRAtExit = DiagnosisValue(d.PRAtExit)
			}
		} else {
			add(diagnosisMissingAttempt)
		}
		// This describes the target's journal, not the repository slot test.
		// A historical completion/abandonment marker requires separate proof.
		if !l.normalMarker && !l.abandonedMarker {
			switch l.initial.State {
			case journal.Blocked:
				r.Reservation, r.Blocker = DiagnosisBlocked, l.initial.Reason
			case journal.Started, journal.Done:
				r.Reservation = DiagnosisReserved
			}
		}
	}
	if l.pending {
		r.ExecutionRecords = DiagnosisPending
		add(diagnosisUnsettled)
	} else if l.event && !l.eventInvalid && l.inventory {
		r.ExecutionRecords = DiagnosisNoneSeen
	} else {
		add(diagnosisLocalUnknown)
	}
	if e.Worker == DiagnosisLive {
		r.Worker = DiagnosisLive
	} else if e.Worker == DiagnosisUncertain || l.pending || l.initial.State == journal.Started {
		r.Worker = DiagnosisUncertain
		add(diagnosisWorkerUncertain)
	}
	return r
}
