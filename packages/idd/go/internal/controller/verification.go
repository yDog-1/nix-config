package controller

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"idd/internal/github"
	"idd/internal/investigator"
	"idd/internal/verification"
)

// VerificationAPI can only admit an exact request and deliver a comment.
// It cannot launch a source worker, reserve a job, or modify a PR or check.
type VerificationAPI interface {
	reportAPI
	VerifyEvidenceRequest(context.Context, github.VerificationRequest) (int, error)
	DependenciesReady(context.Context, github.Number) (bool, error)
}

type VerificationConfig struct {
	Enabled              bool
	Allowlist            []string
	Request              github.VerificationRequest
	Backend              investigator.Backend                                 // packaged Bubblewrap and worker; no model
	GitDir               string                                               // explicitly trusted local object database
	ConfirmAbsentAttempt uint64                                               // same independently verified recovery as investigation
	ReviewSnapshot       func(context.Context, github.Number) (string, error) // trusted PR snapshot, bound requests only
}

// VerificationResult keeps the test outcome separate from the delivery
// receipt. A delivered incomplete-evidence or code-defect report is not a pass.
// An unconfirmed, stale or invalid run never returns a passing result.
type VerificationResult struct {
	Delivery ReportDelivery
	Outcome  verification.Outcome
	Revision string
	Summary  *verification.Summary // only for a confirmed, still-authorized delivery
}

var (
	verificationJobID     = regexp.MustCompile(`^verification-[a-f0-9]{32}$`)
	verificationBlobID    = regexp.MustCompile(`^[a-f0-9]{40}$`)
	errVerificationManual = errors.New("unsupported verification prerequisites; manual evidence required")
)

// DeliverVerification is explicit and opt-in; it is not a review, scheduler,
// check or status transition. The packaged profile never executes source code.
func DeliverVerification(ctx context.Context, api VerificationAPI, cfg VerificationConfig, state string) (VerificationResult, error) {
	r := cfg.Request
	if ctx.Err() != nil || !cfg.Enabled || !enabled(state) || r.Repo != api.Repository() || !slices.Contains(cfg.Allowlist, r.Repo) || cfg.Backend.Model != "" {
		return VerificationResult{}, errInvestigationNotAdmitted
	}
	projection, err := readVerificationFixture(ctx, cfg)
	if err != nil {
		return VerificationResult{}, err
	}
	return deliverVerification(ctx, api, cfg, state, projection, cfg.Backend.RunVerification)
}

func verificationPin(r github.VerificationRequest) (investigator.Approval, bool) {
	if !r.Valid() {
		return investigator.Approval{}, false
	}
	pin := investigator.Approval{Repo: r.Repo, Issue: int64(r.Number), Revision: r.Revision}
	_, err := hex.Decode(pin.Digest[:], []byte(r.FixtureSHA256))
	return pin, err == nil
}

func verificationMarkerScope(r github.VerificationRequest) string {
	return "<!-- issue-dev:verification-report:v1:" + string(r.Kind) + ":" + r.Revision + ":" + eventDigest(r.RequestID)
}

func deliverVerification(ctx context.Context, api VerificationAPI, cfg VerificationConfig, state, projection string, run reportRunner) (VerificationResult, error) {
	r := cfg.Request
	pin, ok := verificationPin(r)
	if !ok || cfg.Backend.Model != "" || !pin.Matches(projection) {
		return VerificationResult{}, errVerificationManual
	}
	if _, ok := verification.ParseFixture(projection); !ok {
		return VerificationResult{}, errVerificationManual
	}
	var followup *reviewVerification
	if r.ReviewBound() {
		var close func()
		var err error
		followup, close, err = lockReviewVerification(ctx, cfg, state)
		if err != nil {
			return VerificationResult{}, err
		}
		defer close()
	}
	encoded, err := json.Marshal(r)
	if err != nil {
		return VerificationResult{}, errVerificationManual
	}
	// Compute the expected observations only after the worker ran (or to
	// reconstruct the already validated body for the same durable attempt).
	var summary verification.Summary
	validatedSummary := func() bool {
		if summary.Profile == verification.Profile {
			return true
		}
		var ok bool
		summary, ok = verification.Evaluate(projection)
		return ok
	}
	delivery, err := deliverReport(ctx, api, InvestigationReportConfig{
		Enabled: cfg.Enabled, ConfirmAbsentAttempt: cfg.ConfirmAbsentAttempt,
		InvestigationExecution: InvestigationExecution{Allowlist: cfg.Allowlist, Approval: pin},
	}, state, r.Number, projection, run, reportTarget{
		admit: func(ctx context.Context) (reportIdentity, error) {
			if ctx.Err() != nil || !enabled(state) {
				return reportIdentity{}, errInvestigationNotAdmitted
			}
			if r.Kind == github.VerifyIssue {
				if ready, err := api.DependenciesReady(ctx, r.Number); err != nil || !ready {
					return reportIdentity{}, errVerificationManual
				}
			}
			count, err := api.VerifyEvidenceRequest(ctx, r)
			if err != nil || count < 1 || count > github.VerificationCommentLimit || ctx.Err() != nil || !enabled(state) {
				return reportIdentity{}, errInvestigationNotAdmitted
			}
			if followup != nil && (!followup.current(ctx, state) || followup.markWaiting() != nil) {
				return reportIdentity{}, errVerificationManual
			}
			return reportIdentity{ID: r.TargetID, canPost: count < github.VerificationCommentLimit}, nil
		},
		prefix: verificationMarkerScope(r), requestKey: eventDigest(r.RequestID),
		revision: r.Revision, fingerprint: eventDigest(string(encoded)), verificationKind: r.Kind,
		validate: func(result investigator.Result) bool {
			return result.Input == pin && verificationJobID.MatchString(result.JobID) && validatedSummary() && result.Text == summary.Canonical()
		},
		verifiedBody: func() (string, bool) {
			if !validatedSummary() {
				return "", false
			}
			return renderVerification(r, summary), true
		},
	})
	result := VerificationResult{Delivery: delivery}
	if err == nil && delivery == ReportDelivered {
		if !validatedSummary() {
			return VerificationResult{}, errReportInvalid
		}
		if followup != nil && summary.Outcome == verification.Passed {
			if !followup.current(ctx, state) || followup.markVerified() != nil {
				return result, errVerificationManual
			}
		}
		result.Outcome, result.Revision, result.Summary = summary.Outcome, r.Revision, &summary
	} else if errors.Is(err, errReportEnvironment) {
		result.Outcome, result.Revision = verification.EnvironmentFailure, r.Revision
	}
	return result, err
}

func renderVerification(r github.VerificationRequest, summary verification.Summary) string {
	kind, base := "Issue", ""
	if r.Kind == github.VerifyPR {
		kind, base = "PR", fmt.Sprintf(" · base `%s`", r.Base)
	}
	var lines strings.Builder
	for i, outcome := range summary.Fixtures {
		fmt.Fprintf(&lines, "- `%s`: `%s`\n", verification.FixtureID(i), outcome)
	}
	bound := ""
	if r.ReviewBound() {
		bound = fmt.Sprintf("Review `%s` · attempt %d · criterion `%s`\n\n", r.ReviewEvent, r.ReviewAttempt, r.Criterion)
	}
	return fmt.Sprintf("**Synthetic verification report (v1)**\n\nRepository: `%s` · %s #%s · revision `%s`%s · request `%s`\n\n%s"+
		"Profile: `%s` · requested evidence: `%s`\n\n"+
		"Approved projection: [fixture provenance](https://github.com/%s/blob/%s/%s) · SHA-256 `%s`\n\n"+
		"Result: **%s** (synthetic profile only).\n\n%s- `refusal-control`: `%s`\n\n"+
		"This report does not run product tests or satisfy any review, CI, release, or merge requirement.\n\n",
		r.Repo, kind, r.Number, r.Revision, base, r.RequestID, bound, summary.Profile, summary.Categories,
		r.Repo, r.Revision, r.EvidencePath, r.FixtureSHA256, summary.Outcome, lines.String(), summary.Refusal)
}
