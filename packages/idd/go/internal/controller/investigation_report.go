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

func reportMarker(receipt string) string {
	if receipt == "" {
		return reportMarkerPrefix + " -->" // recognize legacy reports as conflicts
	}
	return reportMarkerPrefix + ":" + receipt + " -->"
}

type InvestigationReportAPI interface {
	InvestigationExecutionAPI
	Comments(context.Context, github.Number) ([]github.Comment, error)
	PostStatus(context.Context, github.Number, string) error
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
	errReportInvalid = errors.New("investigation report validation failed")
	errReportFailed  = errors.New("investigation did not produce a successful result")
	errReportState   = errors.New("investigation report journal unavailable or mismatched")
	errReportReceipt = errors.New("investigation report receipt is unresolved")
)

type reportRunner func(context.Context, investigator.Approval, string) (investigator.Result, error)

// DeliverInvestigationReport is an opt-in, synthetic-only controller entry
// point. It never dispatches implementation or trusts model text as a command.
// Only the packaged worker behind the #109 sandbox is supported here.
func DeliverInvestigationReport(ctx context.Context, api InvestigationReportAPI, cfg InvestigationReportConfig, state string, number github.Number, snapshot string) (ReportDelivery, error) {
	return deliverInvestigationReport(ctx, api, cfg, state, number, snapshot, cfg.Backend.Run)
}

func deliverInvestigationReport(ctx context.Context, api InvestigationReportAPI, cfg InvestigationReportConfig, state string, number github.Number, snapshot string, run reportRunner) (ReportDelivery, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	repo, pin := api.Repository(), cfg.Approval
	if ctx.Err() != nil || !cfg.Enabled || !enabled(state) || cfg.Backend.Model != investigator.SyntheticReportModel ||
		!github.ValidRepo(repo) || len(repo) > len("yDog-1/")+100 || !number.Valid() || !slices.Contains(cfg.Allowlist, repo) ||
		pin.Repo != repo || pin.Issue != int64(number) || !pin.Matches(snapshot) {
		return "", errInvestigationNotAdmitted
	}
	job, file, err := lockReportJournal(state, repo, number)
	if err != nil {
		return "", errReportState
	}
	defer job.Close()
	j, err := readReportJournal(job, file, pin)
	if err != nil {
		return "", errReportState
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
	var admitted github.Issue
	if j.StartedAt.IsZero() {
		if cfg.ConfirmAbsentAttempt != 0 {
			return "", errReportReceipt
		}
		issue, err := admitInvestigation(ctx, api, cfg.InvestigationExecution, state, number)
		if err != nil || len(issue.ID) > 256 {
			return "", errInvestigationNotAdmitted
		}
		admitted = issue
		j = reportJournal{Version: 1, Pin: pin, IssueID: issue.ID, StartedAt: time.Now().UTC()}
		if status, err := save(); err != nil {
			return status, err
		}
	}
	if j.AttemptedAt.IsZero() {
		if cfg.ConfirmAbsentAttempt != 0 {
			return j.delivery(), errReportReceipt
		}
		if admitted.ID == "" {
			admitted, err = admitInvestigation(ctx, api, cfg.InvestigationExecution, state, number)
		}
		if err != nil || admitted.ID != j.IssueID || !enabled(state) || ctx.Err() != nil {
			return j.delivery(), errInvestigationNotAdmitted
		}
		j.AttemptedAt = time.Now().UTC()
		if status, err := save(); err != nil {
			return status, err
		}
		result, err := run(ctx, pin, snapshot)
		if err != nil || ctx.Err() != nil {
			j.Validation = "failed"
		} else if _, valid := investigator.ValidateReport(result, pin, snapshot); !valid {
			j.Validation = "invalid"
		} else {
			j.Validation = "valid"
		}
		if status, err := save(); err != nil {
			return status, err
		}
	}
	switch j.Validation {
	case "invalid":
		return j.delivery(), errReportInvalid
	case "valid":
		// The saved verdict authorizes only the deterministic, sanitized report
		// for the same pin; the worker's bytes are not stored or rendered.
	default:
		return j.delivery(), errReportFailed // includes an interrupted attempt
	}

	body := renderInvestigationReport(pin, investigator.ProjectionReport(snapshot))
	readReceipt := func() (int64, error) {
		issue, err := api.Issue(ctx, number)
		if err != nil || issue.ID != j.IssueID {
			return 0, errReportReceipt
		}
		comments, err := api.Comments(ctx, number)
		if err != nil || ctx.Err() != nil {
			return 0, errReportReceipt
		}
		return findReportReceipt(comments, body, j.Receipt)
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

	issue, err := admitInvestigation(ctx, api, cfg.InvestigationExecution, state, number)
	if err != nil || issue.ID != j.IssueID || (admitted.ID != "" && !issue.SameSnapshot(admitted)) {
		return j.delivery(), errInvestigationNotAdmitted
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
	_ = api.PostStatus(ctx, number, body+reportMarker(j.Receipt))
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

func findReportReceipt(comments []github.Comment, body, receipt string) (int64, error) {
	var id int64
	for _, comment := range comments {
		if comment.User == nil || comment.User.Type != "User" || !strings.EqualFold(comment.User.Login, "yDog-1") {
			continue
		}
		trimmed := strings.TrimRight(comment.Body, "\r\n")
		last := trimmed[strings.LastIndexByte(trimmed, '\n')+1:]
		if last != reportMarker("") && !strings.HasPrefix(last, reportMarkerPrefix+":") {
			continue
		}
		if receipt == "" || id > 0 || comment.ID <= 0 || comment.Body != body+reportMarker(receipt) {
			return 0, errReportReceipt
		}
		id = comment.ID
	}
	return id, nil
}

func renderInvestigationReport(pin investigator.Approval, report investigator.ReportV1) string {
	// Only this fixed vocabulary, an admitted repository name, and hex IDs
	// can reach GitHub. Do not add snapshot excerpts, worker fields or logs.
	observation := "The synthetic fixture header is absent."
	if report.Observation == investigator.FixtureHeaderPresent {
		observation = "The synthetic fixture header is present."
	}
	return fmt.Sprintf("**Synthetic investigation report (v1)**\n\nRepository: `%s` · Issue #%d · commit `%s`\n\n"+
		"Projection SHA-256: `%x`\n\nObservation: %s Evidence: first line of the approved projection.\n\n"+
		"Uncertainty: this checks only a synthetic projection; it makes no claim about the rest of the repository.\n\n"+
		"Options: review the projection manually or take no action. Recommendation: manual review.\n\n",
		pin.Repo, pin.Issue, pin.Revision, pin.Digest, observation)
}
