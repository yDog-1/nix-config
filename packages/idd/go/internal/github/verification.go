package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"idd/internal/verification"
)

const VerificationCommentLimit = PRInvestigationCommentLimit

var (
	errVerificationRequest  = errors.New("verification target or request not verified")
	verificationAttemptKey  = regexp.MustCompile(`^[a-f0-9]{32}$`)
	verificationFixtureSHA  = regexp.MustCompile(`^[a-f0-9]{64}$`)
	verificationFixturePath = regexp.MustCompile(`^tests/(?:[A-Za-z0-9_][A-Za-z0-9_.-]*/)*[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
)

type VerificationTarget string

const (
	VerifyIssue VerificationTarget = "issue"
	VerifyPR    VerificationTarget = "pr"
)

// VerificationRequest describes the exact original owner comment lookup. Its
// fixture pins are not authority until the authenticated comment matches.
// For Issues, Revision is the default tip and Base must be empty; for PRs,
// Revision is HEAD and Base pins the default tip.
type VerificationRequest struct {
	Kind          VerificationTarget `json:"kind"`
	Repo          string             `json:"repo"`
	Number        Number             `json:"number"`
	TargetID      string             `json:"target_id"`
	RequestID     string             `json:"request_id"`
	AttemptKey    string             `json:"attempt_key"`
	Revision      string             `json:"revision"`
	BaseRef       string             `json:"base_ref"`
	Base          string             `json:"base,omitempty"`
	Profile       string             `json:"profile"`
	Categories    string             `json:"categories"`
	EvidencePath  string             `json:"evidence_path"`
	FixtureSHA256 string             `json:"fixture_sha256"`
	ReviewEvent   string             `json:"review_event,omitempty"`
	ReviewAttempt int                `json:"review_attempt,omitempty"`
	Criterion     string             `json:"criterion,omitempty"`
}

func (r VerificationRequest) ReviewBound() bool { return r.ReviewEvent != "" }

func (r VerificationRequest) validReviewBinding() bool {
	if !r.ReviewBound() {
		return r.ReviewAttempt == 0 && r.Criterion == ""
	}
	return r.Kind == VerifyPR && verificationFixtureSHA.MatchString(r.ReviewEvent) && r.ReviewAttempt >= 1 && r.ReviewAttempt <= 3 &&
		(r.Criterion == "synthetic-fixture-coverage" || r.Criterion == "synthetic-refusal-control")
}

func validVerificationOID(oid string) bool {
	return investigationOID.MatchString(oid) && strings.Trim(oid, "0") != ""
}

func (r VerificationRequest) Valid() bool {
	return r.validReviewBinding() && ValidRepo(r.Repo) && r.Number.Valid() && r.Number <= 2147483647 &&
		investigationNodeID.MatchString(r.TargetID) && investigationNodeID.MatchString(r.RequestID) && r.TargetID != r.RequestID &&
		verificationAttemptKey.MatchString(r.AttemptKey) && validVerificationOID(r.Revision) && r.BaseRef != "" && len(r.BaseRef) <= 256 &&
		((r.Kind == VerifyIssue && r.Base == "") || (r.Kind == VerifyPR && validVerificationOID(r.Base))) &&
		r.Profile == verification.Profile && r.Categories == verification.Categories &&
		len(r.EvidencePath) <= 200 && verificationFixturePath.MatchString(r.EvidencePath) &&
		verificationFixtureSHA.MatchString(r.FixtureSHA256) && strings.Trim(r.FixtureSHA256, "0") != ""
}

func (r VerificationRequest) comment() string {
	pin := r.Revision
	if r.Kind == VerifyPR {
		pin += " " + r.Base
	}
	line := fmt.Sprintf("/agent verify-%s %s #%s %s %s %s %s %s %s",
		r.Kind, r.Repo, r.Number, pin, r.Profile, r.Categories, r.AttemptKey, r.EvidencePath, r.FixtureSHA256)
	if r.ReviewBound() {
		line += fmt.Sprintf(" %s %d %s", r.ReviewEvent, r.ReviewAttempt, r.Criterion)
	}
	return line
}

const issueVerificationQuery = `query IssueVerification($owner: String!, $name: String!, $number: Int!) {
  viewer { id login }
  repository(owner: $owner, name: $name) {
    id nameWithOwner owner { __typename login ... on User { id } }
    defaultBranchRef { name target { oid } }
    issue(number: $number) {
      id number state author { __typename login ... on User { id } }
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

func (c Client) VerifyEvidenceRequest(ctx context.Context, r VerificationRequest) (int, error) {
	if r.Repo != c.repo || !r.Valid() || ctx.Err() != nil {
		return 0, errVerificationRequest
	}
	query := issueVerificationQuery
	if r.Kind == VerifyPR {
		query = prInvestigationQuery
	}
	owner, name, _ := strings.Cut(c.repo, "/")
	raw, err := c.gh(ctx, "graphql", "-f", "query="+query, "-f", "owner="+owner, "-f", "name="+name, "-F", "number="+r.Number.String())
	if err != nil || ctx.Err() != nil {
		return 0, errVerificationRequest
	}
	return verifyEvidenceRequest(r, raw)
}

func verifyEvidenceRequest(r VerificationRequest, raw string) (int, error) {
	if !r.Valid() {
		return 0, errVerificationRequest
	}
	if r.Kind == VerifyPR {
		count, err := verifyPRRequest(PRInvestigationRequest{
			Repo: r.Repo, Number: r.Number, PRID: r.TargetID, RequestID: r.RequestID,
			Head: r.Revision, Base: r.Base, BaseRef: r.BaseRef,
		}, raw, r.comment())
		if err != nil {
			return 0, errVerificationRequest
		}
		return count, nil
	}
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
				Issue struct {
					IssueIdentity
					State    string
					Author   completionActor
					Comments completionConnection[prInvestigationComment]
				}
			}
		}
	}
	if json.Unmarshal([]byte(raw), &response) != nil || !noGraphQLErrors(response.Errors) {
		return 0, errVerificationRequest
	}
	repo := response.Data.Repository
	owner, viewer, issue := repo.Owner, response.Data.Viewer, repo.Issue
	if repo.ID == "" || !strings.EqualFold(repo.NameWithOwner, r.Repo) || owner.Kind != "User" || owner.ID == "" ||
		owner.Login != "yDog-1" || viewer.Login != owner.Login || viewer.ID != owner.ID || issue.Author != owner ||
		issue.Number != r.Number || issue.ID != r.TargetID || issue.State != "OPEN" ||
		repo.DefaultBranchRef.Name != r.BaseRef || repo.DefaultBranchRef.Target.OID != r.Revision {
		return 0, errVerificationRequest
	}
	count, err := verifyOriginalRequest(issue.Comments, owner, r.RequestID, r.comment())
	if err != nil {
		return 0, errVerificationRequest
	}
	return count, nil
}
