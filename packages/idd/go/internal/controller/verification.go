package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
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
	Approval             investigator.Approval
	Backend              investigator.Backend // packaged Bubblewrap and worker; no model
	EvidencePath         string               // trusted repo-relative fixture provenance, not opened by IDD
	ConfirmAbsentAttempt uint64               // same independently verified recovery as investigation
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
	verificationEvidencePath = regexp.MustCompile(`^tests/(?:[A-Za-z0-9_][A-Za-z0-9_.-]*/)*[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	verificationJobID        = regexp.MustCompile(`^verification-[a-f0-9]{32}$`)
	errVerificationManual    = errors.New("unsupported verification prerequisites; manual evidence required")
)

// DeliverVerification is explicit and opt-in; it is not a review, scheduler,
// check or status transition. The packaged profile never executes source code.
func DeliverVerification(ctx context.Context, api VerificationAPI, cfg VerificationConfig, state, projection string) (VerificationResult, error) {
	return deliverVerification(ctx, api, cfg, state, projection, cfg.Backend.RunVerification)
}

func deliverVerification(ctx context.Context, api VerificationAPI, cfg VerificationConfig, state, projection string, run reportRunner) (VerificationResult, error) {
	r, pin := cfg.Request, cfg.Approval
	if !r.Valid() || r.Repo != pin.Repo || int64(r.Number) != pin.Issue || r.Revision != pin.Revision || cfg.Backend.Model != "" ||
		len(cfg.EvidencePath) > 200 || !verificationEvidencePath.MatchString(cfg.EvidencePath) || !pin.Matches(projection) {
		return VerificationResult{}, errVerificationManual
	}
	summary, ok := verification.Evaluate(projection)
	if !ok {
		return VerificationResult{}, errVerificationManual
	}
	encoded, err := json.Marshal(struct {
		Request      github.VerificationRequest
		EvidencePath string
	}{r, cfg.EvidencePath})
	if err != nil {
		return VerificationResult{}, errVerificationManual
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
			return reportIdentity{ID: r.TargetID, canPost: count < github.VerificationCommentLimit}, nil
		},
		prefix:   "<!-- issue-dev:verification-report:v1:" + string(r.Kind) + ":" + r.Revision,
		revision: r.Revision, fingerprint: eventDigest(string(encoded)), verificationKind: r.Kind,
		body: renderVerification(r, cfg.EvidencePath, summary),
		validate: func(result investigator.Result) bool {
			return result.Input == pin && verificationJobID.MatchString(result.JobID) && result.Text == summary.Canonical()
		},
	})
	result := VerificationResult{Delivery: delivery}
	if err == nil && delivery == ReportDelivered {
		result.Outcome, result.Revision, result.Summary = summary.Outcome, r.Revision, &summary
	} else if errors.Is(err, errReportEnvironment) {
		result.Outcome, result.Revision = verification.EnvironmentFailure, r.Revision
	}
	return result, err
}

func renderVerification(r github.VerificationRequest, evidencePath string, summary verification.Summary) string {
	kind, base := "Issue", ""
	if r.Kind == github.VerifyPR {
		kind, base = "PR", fmt.Sprintf(" · base `%s`", r.Base)
	}
	var lines strings.Builder
	for i, outcome := range summary.Fixtures {
		fmt.Fprintf(&lines, "- `fixture-%02d`: `%s`\n", i+1, outcome)
	}
	return fmt.Sprintf("**Synthetic verification report (v1)**\n\nRepository: `%s` · %s #%s · revision `%s`%s · request `%s`\n\n"+
		"Profile: `%s` · requested evidence: `%s`\n\n"+
		"Approved projection: [fixture provenance](https://github.com/%s/blob/%s/%s) · SHA-256 `%s`\n\n"+
		"Result: **%s** (synthetic profile only).\n\n%s- `refusal-control`: `%s`\n\n"+
		"This report does not run product tests or satisfy any review, CI, release, or merge requirement.\n\n",
		r.Repo, kind, r.Number, r.Revision, base, r.RequestID, summary.Profile, summary.Categories,
		r.Repo, r.Revision, evidencePath, summary.Digest, summary.Outcome, lines.String(), summary.Refusal)
}
