package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"idd/internal/github"
)

type AutopilotAPI interface {
	Issue(context.Context, github.Number) (github.Issue, error)
	ParentGrant(context.Context, github.Number) (github.ParentGrant, error)
	DependenciesReady(context.Context, github.Number) (bool, error)
}

// VerifyAutopilot verifies a current grant without writing state or dispatching
// work. The owner-authored parent grant must name the exact current leaf, and
// the leaf must point back to that parent in the same managed repository.
func VerifyAutopilot(ctx context.Context, api AutopilotAPI, state, repo string, parent, child github.Number) bool {
	if !enabled(state) || !github.ValidRepo(repo) || !parent.Valid() || !child.Valid() || parent == child {
		return false
	}
	_, err := os.Lstat(filepath.Join(state, "jobs", repo, "issue-"+child.String(), "initial-abandoned"))
	if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	issue, err := api.Issue(ctx, child)
	if err != nil || issue.HasPR || !issue.Owned || !issue.Open || !issue.Leaf || issue.ID == "" || issue.Parent == nil {
		return false
	}
	grant, err := api.ParentGrant(ctx, parent)
	if err != nil || grant.ID == "" || *issue.Parent != (github.IssueIdentity{ID: grant.ID, Number: parent}) {
		return false
	}
	if !slices.Contains(grant.Children, github.IssueIdentity{ID: issue.ID, Number: child}) {
		return false
	}
	ready, err := api.DependenciesReady(ctx, child)
	return err == nil && ready
}
