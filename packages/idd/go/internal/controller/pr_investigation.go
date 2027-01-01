package controller

import (
	"context"
	"encoding/json"
	"fmt"

	"idd/internal/github"
	"idd/internal/investigator"
)

type PRInvestigationReportAPI interface {
	reportAPI
	VerifyPRInvestigation(context.Context, github.PRInvestigationRequest) (int, error)
}

type PRInvestigationReportConfig struct {
	InvestigationReportConfig
	Request github.PRInvestigationRequest
}

// DeliverPRInvestigationReport is the explicit, synthetic-only PR intake.
// It does not run on a scheduler, review or repair event. The trusted caller
// pins the projection and supplies the expected request receipt out of band.
func DeliverPRInvestigationReport(ctx context.Context, api PRInvestigationReportAPI, cfg PRInvestigationReportConfig, state, snapshot string) (ReportDelivery, error) {
	return deliverPRInvestigationReport(ctx, api, cfg, state, snapshot, cfg.Backend.Run)
}

func deliverPRInvestigationReport(ctx context.Context, api PRInvestigationReportAPI, cfg PRInvestigationReportConfig, state, snapshot string, run reportRunner) (ReportDelivery, error) {
	r, pin := cfg.Request, cfg.Approval
	if !r.Valid() || r.Repo != pin.Repo || int64(r.Number) != pin.Issue || r.Head != pin.Revision {
		return "", errInvestigationNotAdmitted
	}
	encoded, err := json.Marshal(r)
	if err != nil {
		return "", errInvestigationNotAdmitted
	}
	return deliverReport(ctx, api, cfg.InvestigationReportConfig, state, r.Number, snapshot, run, reportTarget{
		admit: func(ctx context.Context) (reportIdentity, error) {
			if ctx.Err() != nil || !enabled(state) {
				return reportIdentity{}, errInvestigationNotAdmitted
			}
			count, err := api.VerifyPRInvestigation(ctx, r)
			if err != nil || count < 1 || count > github.PRInvestigationCommentLimit || ctx.Err() != nil || !enabled(state) {
				return reportIdentity{}, errInvestigationNotAdmitted
			}
			// The report itself occupies a comment slot. Read-only checks still
			// accept a full page so that they can confirm the resulting receipt.
			return reportIdentity{ID: r.PRID, canPost: count < github.PRInvestigationCommentLimit}, nil
		},
		prefix:      reportMarkerPrefix + "-pr:" + r.Head,
		prHead:      r.Head,
		fingerprint: eventDigest(string(encoded)),
		body: renderProjectionReport(fmt.Sprintf("PR #%s · HEAD `%s` · base `%s` · scope `%s` · request `%s`",
			r.Number, r.Head, r.Base, r.Scope, r.RequestID), pin, investigator.ProjectionReport(snapshot)),
	})
}
