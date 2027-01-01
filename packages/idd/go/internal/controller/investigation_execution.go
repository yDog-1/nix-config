package controller

import (
	"context"
	"errors"
	"slices"
	"time"

	"idd/internal/github"
	"idd/internal/investigator"
)

// InvestigationExecutionAPI can verify admission but cannot publish results or
// start an implementation worker.
type InvestigationExecutionAPI interface {
	Repository() string
	Issue(context.Context, github.Number) (github.Issue, error)
	DependenciesReady(context.Context, github.Number) (bool, error)
	OwnerAccount(context.Context) (bool, error)
}

type InvestigationExecution struct {
	Allowlist []string
	Approval  investigator.Approval
	Backend   investigator.Backend
}

var errInvestigationNotAdmitted = errors.New("investigation request not admitted")

// ExecuteInvestigation is a separate, explicit entry point for the synthetic
// executor. The scheduled status-only preflight does not call it; no result
// delivery, job journal, or implementation reservation is made here.
func ExecuteInvestigation(ctx context.Context, api InvestigationExecutionAPI, cfg InvestigationExecution, state string, number github.Number, snapshot string) (investigator.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := admitInvestigation(ctx, api, cfg, state, number); err != nil {
		return investigator.Result{}, err
	}
	return cfg.Backend.Run(ctx, cfg.Approval, snapshot)
}

func admitInvestigation(ctx context.Context, api InvestigationExecutionAPI, cfg InvestigationExecution, state string, number github.Number) (github.Issue, error) {
	repo := api.Repository()
	if ctx.Err() != nil || !enabled(state) || !github.ValidRepo(repo) || !number.Valid() ||
		!slices.Contains(cfg.Allowlist, repo) || cfg.Approval.Repo != repo || cfg.Approval.Issue != int64(number) {
		return github.Issue{}, errInvestigationNotAdmitted
	}
	issue, err := api.Issue(ctx, number)
	if err != nil || issue.ID == "" || !issue.Open || !issue.Owned || issue.Investigation != github.Requested || issue.HasPR {
		return github.Issue{}, errInvestigationNotAdmitted
	}
	if ready, err := api.DependenciesReady(ctx, number); err != nil || !ready {
		return github.Issue{}, errInvestigationNotAdmitted
	}
	if owner, err := api.OwnerAccount(ctx); err != nil || !owner {
		return github.Issue{}, errInvestigationNotAdmitted
	}
	fresh, err := api.Issue(ctx, number)
	if err != nil || !fresh.SameSnapshot(issue) || !enabled(state) || ctx.Err() != nil {
		return github.Issue{}, errInvestigationNotAdmitted
	}
	return issue, nil
}
