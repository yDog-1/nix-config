package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	PRInvestigationScope        = "synthetic-projection-v1"
	PRInvestigationCommentLimit = 100 // one complete GraphQL comments page
)

var (
	investigationOID    = regexp.MustCompile(`^[a-f0-9]{40}$`)
	investigationNodeID = regexp.MustCompile(`^[A-Za-z0-9_+/=-]{1,128}$`)
	errPRInvestigation  = errors.New("PR investigation target or request not verified")
)

// PRInvestigationRequest is supplied by a trusted caller, not parsed from
// arbitrary text. RequestID is the GitHub node ID of the PR conversation comment.
type PRInvestigationRequest struct {
	Repo                       string
	Number                     Number
	PRID, RequestID            string
	Head, BaseRef, Base, Scope string
}

func (r PRInvestigationRequest) Valid() bool {
	return ValidRepo(r.Repo) && r.Number.Valid() && r.Number <= 2147483647 &&
		investigationNodeID.MatchString(r.PRID) && investigationNodeID.MatchString(r.RequestID) && r.PRID != r.RequestID &&
		investigationOID.MatchString(r.Head) && investigationOID.MatchString(r.Base) &&
		strings.Trim(r.Head, "0") != "" && strings.Trim(r.Base, "0") != "" &&
		r.BaseRef != "" && len(r.BaseRef) <= 256 && r.Scope == PRInvestigationScope
}

func (r PRInvestigationRequest) comment() string {
	return fmt.Sprintf("/agent investigate-pr %s #%s %s %s %s", r.Repo, r.Number, r.Head, r.Base, r.Scope)
}

const prInvestigationQuery = `query PRInvestigation($owner: String!, $name: String!, $number: Int!) {
  viewer { id login }
  repository(owner: $owner, name: $name) {
    id nameWithOwner owner { __typename login ... on User { id } }
    defaultBranchRef { name target { oid } }
    pullRequest(number: $number) {
      id number state headRefOid baseRefOid baseRefName isCrossRepository
      author { __typename login ... on User { id } }
      headRepository { id nameWithOwner }
      comments(first: 100) {
        totalCount pageInfo { hasNextPage endCursor }
        nodes {
          id body createdAt isMinimized lastEditedAt includesCreatedEdit
          author { __typename login ... on User { id } }
        }
      }
    }
  }
}`

type prInvestigationComment struct {
	ID                               string
	Body                             *string
	CreatedAt                        time.Time
	IsMinimized, IncludesCreatedEdit *bool
	LastEditedAt                     json.RawMessage
	Author                           completionActor
}

// VerifyPRInvestigation reads one bounded, complete snapshot. It verifies the
// authenticated owner, exact PR, current default base and original comment
// together, independent of the implementation/review/repair classifiers. The
// verified comment count is returned even at capacity for read-only recovery.
func (c Client) VerifyPRInvestigation(ctx context.Context, r PRInvestigationRequest) (int, error) {
	if r.Repo != c.repo || !r.Valid() || ctx.Err() != nil {
		return 0, errPRInvestigation
	}
	owner, name, _ := strings.Cut(c.repo, "/")
	raw, err := c.gh(ctx, "graphql", "-f", "query="+prInvestigationQuery, "-f", "owner="+owner, "-f", "name="+name, "-F", "number="+r.Number.String())
	if err != nil || ctx.Err() != nil {
		return 0, errPRInvestigation
	}
	return verifyPRInvestigation(r, raw)
}

func verifyPRInvestigation(r PRInvestigationRequest, raw string) (int, error) {
	var response struct {
		Errors json.RawMessage
		Data   struct {
			Viewer     completionActor
			Repository struct {
				completionRepoKey
				Owner            completionActor
				DefaultBranchRef struct {
					Name   string
					Target struct{ OID string }
				}
				PullRequest struct {
					IssueIdentity
					State, HeadRefOID, BaseRefOID, BaseRefName string
					IsCrossRepository                          *bool
					Author                                     completionActor
					HeadRepository                             completionRepoKey
					Comments                                   completionConnection[prInvestigationComment]
				}
			}
		}
	}
	if json.Unmarshal([]byte(raw), &response) != nil {
		return 0, errPRInvestigation
	}
	if len(response.Errors) != 0 {
		var errs []json.RawMessage
		if json.Unmarshal(response.Errors, &errs) != nil || errs == nil || len(errs) != 0 {
			return 0, errPRInvestigation
		}
	}
	repo := response.Data.Repository
	p, owner, viewer := repo.PullRequest, repo.Owner, response.Data.Viewer
	if repo.ID == "" || !strings.EqualFold(repo.NameWithOwner, r.Repo) || owner.Kind != "User" || owner.ID == "" ||
		owner.Login != "yDog-1" || viewer.Login != owner.Login || viewer.ID != owner.ID || p.Author != owner ||
		p.Number != r.Number || p.ID != r.PRID || p.State != "OPEN" || p.IsCrossRepository == nil || *p.IsCrossRepository ||
		p.HeadRepository != repo.completionRepoKey || p.HeadRefOID != r.Head || p.BaseRefName != r.BaseRef ||
		p.BaseRefOID != r.Base || repo.DefaultBranchRef.Name != r.BaseRef || repo.DefaultBranchRef.Target.OID != r.Base ||
		!p.Comments.complete() || len(p.Comments.Nodes) > PRInvestigationCommentLimit {
		return 0, errPRInvestigation
	}
	seen := make(map[string]bool)
	command, found := r.comment(), false
	for _, comment := range p.Comments.Nodes {
		if !investigationNodeID.MatchString(comment.ID) || comment.Body == nil || seen[comment.ID] {
			return 0, errPRInvestigation
		}
		seen[comment.ID] = true
		if comment.ID != r.RequestID && (comment.Author != owner || *comment.Body != command) {
			continue
		}
		if comment.ID != r.RequestID || comment.Author != owner || *comment.Body != command || comment.CreatedAt.IsZero() ||
			comment.IsMinimized == nil || *comment.IsMinimized || comment.IncludesCreatedEdit == nil || *comment.IncludesCreatedEdit ||
			string(comment.LastEditedAt) != "null" {
			return 0, errPRInvestigation
		}
		found = true
	}
	if !found {
		return 0, errPRInvestigation
	}
	return len(p.Comments.Nodes), nil
}
