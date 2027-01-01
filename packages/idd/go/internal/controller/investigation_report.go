package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"idd/internal/github"
	"idd/internal/investigator"
)

const reportMarkerPrefix = "<!-- issue-dev:investigation-report:v1"

func reportMarker(receipt string) string { return markerFor(reportMarkerPrefix, receipt) }

func markerFor(prefix, receipt string) string {
	if receipt == "" {
		return prefix + " -->" // recognize uncorrelated reports as conflicts
	}
	return prefix + ":" + receipt + " -->"
}

type reportAPI interface {
	Repository() string
	Comments(context.Context, github.Number) ([]github.Comment, error)
	PostStatus(context.Context, github.Number, string) error
}

type InvestigationReportAPI interface {
	InvestigationExecutionAPI
	reportAPI
}

type InvestigationReportConfig struct {
	InvestigationExecution
	Enabled bool
	// Set only in an explicit operator recovery call, after independently
	// verifying that this exact journal's attempt never created a comment.
	// An empty listing, HTTP error or deadline is not proof of non-delivery.
	ConfirmAbsentAttempt uint64
}

type ReportDelivery string

const (
	ReportNotDelivered ReportDelivery = "confirmed-no-delivery"
	ReportUncertain    ReportDelivery = "delivery-uncertain"
	ReportDelivered    ReportDelivery = "delivered"
)

var (
	errReportInvalid     = errors.New("investigation report validation failed")
	errReportFailed      = errors.New("investigation did not produce a successful result")
	errReportState       = errors.New("investigation report journal unavailable or mismatched")
	errReportReceipt     = errors.New("investigation report receipt is unresolved")
	errReportCapacity    = errors.New("no comment slot available for an observable report")
	errReportEnvironment = errors.New("verification environment failed")
	errReportCancelled   = errors.New("verification execution cancelled")
)

type reportRunner func(context.Context, investigator.Approval, string) (investigator.Result, error)

// DeliverInvestigationReport is an opt-in, synthetic-only controller entry
// point. It never dispatches implementation or trusts model text as a command.
// Only the packaged worker behind the #109 sandbox is supported here.
func DeliverInvestigationReport(ctx context.Context, api InvestigationReportAPI, cfg InvestigationReportConfig, state string, number github.Number, snapshot string) (ReportDelivery, error) {
	return deliverInvestigationReport(ctx, api, cfg, state, number, snapshot, cfg.Backend.Run)
}

func deliverInvestigationReport(ctx context.Context, api InvestigationReportAPI, cfg InvestigationReportConfig, state string, number github.Number, snapshot string, run reportRunner) (ReportDelivery, error) {
	return deliverReport(ctx, api, cfg, state, number, snapshot, run, reportTarget{
		admit: func(ctx context.Context) (reportIdentity, error) {
			issue, err := admitInvestigation(ctx, api, cfg.InvestigationExecution, state, number)
			return reportIdentity{ID: issue.ID, issue: issue, canPost: true}, err
		},
		receiptIdentity: func(ctx context.Context) (string, error) {
			issue, err := api.Issue(ctx, number)
			return issue.ID, err
		},
		prefix: reportMarkerPrefix,
		body:   renderInvestigationReport(cfg.Approval, investigator.ProjectionReport(snapshot)),
	})
}

type reportIdentity struct {
	ID      string
	issue   github.Issue // Issue-only snapshot comparison
	canPost bool         // separate from read-only admission and receipt reconciliation
}

type reportTarget struct {
	admit                 func(context.Context) (reportIdentity, error)
	receiptIdentity       func(context.Context) (string, error) // Issue-only
	prefix, body          string
	revision, fingerprint string // pinned conversation requests (PR investigation or verification)
	verificationKind      github.VerificationTarget
	requestKey            string                         // verification only; part of the journal filename, not the lock
	validate              func(investigator.Result) bool // nil for investigation
	verifiedBody          func() (string, bool)          // rendered only after worker validation
}

func deliverReport(ctx context.Context, api reportAPI, cfg InvestigationReportConfig, state string, number github.Number, snapshot string, run reportRunner, target reportTarget) (ReportDelivery, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	repo, pin := api.Repository(), cfg.Approval
	if ctx.Err() != nil || !cfg.Enabled || !enabled(state) ||
		(target.validate == nil && cfg.Backend.Model != investigator.SyntheticReportModel) ||
		!github.ValidRepo(repo) || len(repo) > len("yDog-1/")+100 || !number.Valid() || !slices.Contains(cfg.Allowlist, repo) ||
		pin.Repo != repo || pin.Issue != int64(number) || !pin.Matches(snapshot) {
		return "", errInvestigationNotAdmitted
	}
	job, file, err := lockPinnedReportJournal(state, repo, number, target.revision, target.verificationKind, target.requestKey)
	if err != nil {
		return "", errReportState
	}
	defer job.Close()
	j, err := readReportJournal(job, file, pin)
	if err != nil || (!j.StartedAt.IsZero() && j.Target != target.fingerprint) {
		return "", errReportState
	}
	var admitted reportIdentity
	if target.revision != "" {
		// Even a resolved receipt isn't success for a stale or revoked request.
		admitted, err = target.admit(ctx)
		if err != nil || (!j.StartedAt.IsZero() && admitted.ID != j.IssueID) {
			if j.CommentID > 0 {
				return "", errInvestigationNotAdmitted
			}
			return j.delivery(), errInvestigationNotAdmitted
		}
	}
	save := func() (ReportDelivery, error) {
		if err := j.save(job, file); err != nil {
			return "", errReportState
		}
		return j.delivery(), nil
	}
	if j.CommentID > 0 {
		return ReportDelivered, nil
	}
	if j.StartedAt.IsZero() {
		if cfg.ConfirmAbsentAttempt != 0 {
			return "", errReportReceipt
		}
		if admitted.ID == "" {
			admitted, err = target.admit(ctx)
		}
		if err != nil || len(admitted.ID) > 256 {
			return "", errInvestigationNotAdmitted
		}
		j = reportJournal{Version: 1, Pin: pin, IssueID: admitted.ID, Target: target.fingerprint, StartedAt: time.Now().UTC()}
		if status, err := save(); err != nil {
			return status, err
		}
	}
	if j.AttemptedAt.IsZero() {
		if cfg.ConfirmAbsentAttempt != 0 {
			return j.delivery(), errReportReceipt
		}
		if target.revision != "" {
			// A report with our marker scope but no matching local intent is a
			// conflict, not evidence of completion or permission to run again.
			comments, readErr := api.Comments(ctx, number)
			if _, receiptErr := findReportReceipt(comments, target.body, "", target.prefix); readErr != nil || receiptErr != nil || ctx.Err() != nil {
				return j.delivery(), errReportReceipt
			}
			admitted, err = target.admit(ctx)
		} else if admitted.ID == "" {
			admitted, err = target.admit(ctx)
		}
		if err != nil || admitted.ID != j.IssueID || !enabled(state) || ctx.Err() != nil {
			return j.delivery(), errInvestigationNotAdmitted
		}
		if !admitted.canPost {
			return j.delivery(), errReportCapacity
		}
		j.AttemptedAt = time.Now().UTC()
		if status, err := save(); err != nil {
			return status, err
		}
		if !enabled(state) || ctx.Err() != nil {
			return j.delivery(), errInvestigationNotAdmitted
		}
		result, err := run(ctx, pin, snapshot)
		switch {
		case target.validate != nil && ctx.Err() != nil:
			j.Validation = "cancelled"
		case target.validate != nil && err != nil:
			j.Validation = "environment-failure"
		case err != nil || ctx.Err() != nil:
			j.Validation = "failed"
		default:
			var valid bool
			if target.validate != nil {
				valid = target.validate(result)
			} else {
				_, valid = investigator.ValidateReport(result, pin, snapshot)
			}
			j.Validation = "invalid"
			if valid {
				j.Validation = "valid"
			}
		}
		if status, err := save(); err != nil {
			return status, err
		}
	}
	switch j.Validation {
	case "invalid":
		return j.delivery(), errReportInvalid
	case "environment-failure":
		return j.delivery(), errReportEnvironment
	case "cancelled":
		return j.delivery(), errReportCancelled
	case "valid":
		// The saved verdict authorizes only the deterministic, sanitized report
		// for the same pin; the worker's bytes are not stored or rendered.
	default:
		return j.delivery(), errReportFailed // includes an interrupted attempt
	}

	if target.verifiedBody != nil {
		var ok bool
		if target.body, ok = target.verifiedBody(); !ok {
			return j.delivery(), errReportInvalid
		}
	}
	readReceipt := func() (int64, error) {
		if target.revision == "" {
			targetID, err := target.receiptIdentity(ctx)
			if err != nil || targetID != j.IssueID {
				return 0, errReportReceipt
			}
		}
		comments, err := api.Comments(ctx, number)
		if err != nil || ctx.Err() != nil {
			return 0, errReportReceipt
		}
		if target.revision != "" {
			// Recheck after reading the receipt, including after POST. A changed
			// target or withdrawn request cannot settle an outstanding intent.
			if fresh, err := target.admit(ctx); err != nil || fresh.ID != j.IssueID {
				return 0, errReportReceipt
			}
		}
		return findReportReceipt(comments, target.body, j.Receipt, target.prefix)
	}
	id, err := readReceipt()
	if err != nil {
		return j.delivery(), errReportReceipt
	}
	if id > 0 {
		j.CommentID = id
		return save()
	}
	if j.delivery() == ReportUncertain {
		if cfg.ConfirmAbsentAttempt != j.PostAttempts {
			return ReportUncertain, errReportReceipt
		}
		j.confirmAbsent()
		if status, err := save(); err != nil {
			return status, err
		}
	} else if cfg.ConfirmAbsentAttempt != 0 {
		return j.delivery(), errReportReceipt // stale recovery request
	}

	fresh, err := target.admit(ctx)
	if err != nil || fresh.ID != j.IssueID || (target.revision == "" && admitted.ID != "" && !fresh.issue.SameSnapshot(admitted.issue)) {
		return j.delivery(), errInvestigationNotAdmitted
	}
	if !fresh.canPost {
		return j.delivery(), errReportCapacity
	}
	if j.PostAttempts == ^uint64(0) {
		return j.delivery(), errReportState
	}
	// Give each durable intent its own correlation marker, including retries.
	// No model output or preexisting comment can choose this value.
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return j.delivery(), errReportState
	}
	j.Receipt = hex.EncodeToString(nonce[:])
	j.PostAttempts++
	if status, err := save(); err != nil {
		return status, err
	}
	if !enabled(state) || ctx.Err() != nil {
		j.confirmAbsent() // we know this call never invoked POST
		status, err := save()
		if err == nil {
			err = errInvestigationNotAdmitted
		}
		return status, err
	}
	// A success response or an error alone is not completion. Do not retry
	// in this call, including on timeout, lost response, or a failed read.
	_ = api.PostStatus(ctx, number, target.body+markerFor(target.prefix, j.Receipt))
	if ctx.Err() != nil {
		return ReportUncertain, errReportReceipt
	}
	id, err = readReceipt()
	if err != nil || id <= 0 {
		return ReportUncertain, errReportReceipt
	}
	j.CommentID = id
	return save()
}

func findReportReceipt(comments []github.Comment, body, receipt, prefix string) (int64, error) {
	var id int64
	for _, comment := range comments {
		if comment.User == nil || comment.User.Type != "User" || !strings.EqualFold(comment.User.Login, "yDog-1") {
			continue
		}
		trimmed := strings.TrimRight(comment.Body, "\r\n")
		last := trimmed[strings.LastIndexByte(trimmed, '\n')+1:]
		if last != markerFor(prefix, "") && !strings.HasPrefix(last, prefix+":") {
			continue
		}
		if receipt == "" || id > 0 || comment.ID <= 0 || comment.Body != body+markerFor(prefix, receipt) {
			return 0, errReportReceipt
		}
		id = comment.ID
	}
	return id, nil
}

func renderInvestigationReport(pin investigator.Approval, report investigator.ReportV1) string {
	return renderProjectionReport(fmt.Sprintf("Issue #%d · commit `%s`", pin.Issue, pin.Revision), pin, report)
}

func renderProjectionReport(identity string, pin investigator.Approval, report investigator.ReportV1) string {
	// Only this fixed vocabulary, an admitted repository name, and validated IDs
	// can reach GitHub. Do not add snapshot excerpts, worker fields or logs.
	observation := "The synthetic fixture header is absent."
	if report.Observation == investigator.FixtureHeaderPresent {
		observation = "The synthetic fixture header is present."
	}
	return fmt.Sprintf("**Synthetic investigation report (v1)**\n\nRepository: `%s` · %s\n\n"+
		"Projection SHA-256: `%x`\n\nObservation: %s Evidence: first line of the approved projection.\n\n"+
		"Uncertainty: this checks only a synthetic projection; it makes no claim about the rest of the repository.\n\n"+
		"Options: review the projection manually or take no action. Recommendation: manual review.\n\n",
		pin.Repo, identity, pin.Digest, observation)
}
