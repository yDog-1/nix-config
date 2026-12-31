package github

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// NormalCompletionEvidence proves historical completion, not authority to act
// on a PR. RelatedPRs is the sorted set of local PR numbers to lock.
type NormalCompletionEvidence struct {
	IssueID, PRID, MergeOID string
	PR                      Number
	RelatedPRs              []Number
	RelatedPRIdentities     []IssueIdentity
	Revision                NormalCompletionRevision
}

// NormalCompletionRevision binds the trusted remote observation to a receipt.
type NormalCompletionRevision struct {
	RepositoryID, Repository, OwnerID, OwnerLogin string
	DefaultBranch, ClosureEventID, HeadBranch     string
	Issue                                         Number
	ClosedAt, MergedAt                            time.Time
	TimelineCount                                 int
}

// Equal compares independent observations before and after acquiring locks.
func (e NormalCompletionEvidence) Equal(other NormalCompletionEvidence) bool {
	return e.IssueID == other.IssueID && e.PR == other.PR && e.PRID == other.PRID && e.MergeOID == other.MergeOID &&
		e.Revision == other.Revision && slices.Equal(e.RelatedPRs, other.RelatedPRs) && slices.Equal(e.RelatedPRIdentities, other.RelatedPRIdentities)
}

const completionRepositoryFields = `
  id nameWithOwner owner { __typename login ... on User { id } } defaultBranchRef { name }`
const completionIssueSelection = `id number state stateReason closedAt`
const completionTransitions = `itemTypes: [CLOSED_EVENT, REOPENED_EVENT]`
const completionEventFields = `
  __typename
  ... on ClosedEvent {
    id createdAt stateReason closable { ... on Issue { id number } }
    closer { __typename ... on PullRequest { id number repository { id nameWithOwner } } }
  }
  ... on ReopenedEvent { id createdAt closable { ... on Issue { id number } } }`
const completionPageFields = `totalCount pageInfo { hasNextPage endCursor }`

const completionTimelineQuery = `query NormalCompletionTimeline($owner: String!, $name: String!, $number: Int!, $cursor: String) {
  repository(owner: $owner, name: $name) {` + completionRepositoryFields + `
    issue(number: $number) { ` + completionIssueSelection + `
      timelineItems(first: 100, after: $cursor, ` + completionTransitions + `) {
        ` + completionPageFields + ` nodes { ` + completionEventFields + ` }
      }
    }
  }
}`

const completionPullQuery = `query NormalCompletionPull($owner: String!, $name: String!, $number: Int!, $pull: Int!, $head: String!) {
  repository(owner: $owner, name: $name) {` + completionRepositoryFields + `
    issue(number: $number) { ` + completionIssueSelection + `
      timelineItems(last: 1, ` + completionTransitions + `) { totalCount nodes { ` + completionEventFields + ` } }
      closedByPullRequestsReferences(first: 100, includeClosedPrs: true) {
        ` + completionPageFields + ` nodes { id number state repository { id nameWithOwner } }
      }
    }
    branchPRs: pullRequests(first: 100, headRefName: $head, states: [OPEN, CLOSED, MERGED]) {
      ` + completionPageFields + ` nodes { id number state headRefName repository { id nameWithOwner } }
    }
    pullRequest(number: $pull) {
      id number state merged mergedAt mergeCommit { oid }
      author { __typename login ... on User { id } }
      repository { id nameWithOwner } headRepository { id nameWithOwner }
      isCrossRepository headRefName baseRefName
      closingIssuesReferences(first: 100) {
        ` + completionPageFields + ` nodes { id number repository { id nameWithOwner } }
      }
    }
  }
}`

type completionRepoKey struct {
	ID, NameWithOwner string
}

type completionActor struct {
	Kind      string `json:"__typename"`
	Login, ID string
}

type completionIssueState struct {
	IssueIdentity
	State, StateReason string
	ClosedAt           time.Time
}

type completionRepo struct {
	completionRepoKey
	Owner            completionActor
	DefaultBranchRef struct{ Name string }
	Issue            struct {
		completionIssueState
		TimelineItems                  completionConnection[completionEvent]
		ClosedByPullRequestsReferences completionConnection[completionPullRef]
	}
	BranchPRs   completionConnection[completionPullRef]
	PullRequest struct {
		completionPullRef
		Author                  completionActor
		HeadRepository          completionRepoKey
		BaseRefName             string
		IsCrossRepository       *bool
		Merged                  bool
		MergedAt                time.Time
		MergeCommit             struct{ OID string }
		ClosingIssuesReferences completionConnection[completionIssueRef]
	}
}

type completionIssueRef struct {
	IssueIdentity
	Repository completionRepoKey
}

type completionPullRef struct {
	IssueIdentity
	Repository         completionRepoKey
	State, HeadRefName string
}

type completionCloser struct {
	Kind string `json:"__typename"`
	completionPullRef
}

type completionCloserField struct {
	Present bool
	Value   *completionCloser
}

func (c *completionCloserField) UnmarshalJSON(data []byte) error {
	c.Present = true
	return json.Unmarshal(data, &c.Value)
}

type completionEvent struct {
	Kind            string `json:"__typename"`
	ID, StateReason string
	CreatedAt       time.Time
	Closable        IssueIdentity
	Closer          completionCloserField
}

type completionStamp struct {
	Repo       completionRepoKey
	Owner      completionActor
	DefaultRef string
	Issue      completionIssueState
}

func (r completionRepo) stamp(repo string, n Number) (completionStamp, error) {
	owner, _, _ := strings.Cut(repo, "/")
	if r.ID == "" || !strings.EqualFold(r.NameWithOwner, repo) || r.DefaultBranchRef.Name == "" ||
		r.Owner.Kind != "User" || r.Owner.ID == "" || !strings.EqualFold(r.Owner.Login, owner) {
		return completionStamp{}, errors.New("repository, owner or default-branch identity could not be verified")
	}
	i := r.Issue.completionIssueState
	if i.Number != n || i.ID == "" {
		return completionStamp{}, errors.New("issue identity could not be verified")
	}
	if i.State != "CLOSED" || i.StateReason != "COMPLETED" || i.ClosedAt.IsZero() {
		return completionStamp{}, errors.New("issue is not verified closed as completed")
	}
	return completionStamp{Repo: r.completionRepoKey, Owner: r.Owner, DefaultRef: r.DefaultBranchRef.Name, Issue: i}, nil
}

type completionConnection[T any] struct {
	TotalCount *int
	PageInfo   struct {
		HasNextPage *bool
		EndCursor   string
	}
	Nodes []T
}

func (p completionConnection[T]) page() (total int, more bool, err error) {
	if p.TotalCount == nil || p.PageInfo.HasNextPage == nil || p.Nodes == nil ||
		len(p.Nodes) > *p.TotalCount || len(p.Nodes) > 100 ||
		(len(p.Nodes) > 0 && p.PageInfo.EndCursor == "") {
		return 0, false, errors.New("missing or invalid connection page")
	}
	return *p.TotalCount, *p.PageInfo.HasNextPage, nil
}

func (p completionConnection[T]) complete() bool {
	total, more, err := p.page()
	return err == nil && !more && total == len(p.Nodes)
}

func (c Client) completionQuery(ctx context.Context, n Number, query string, fields ...string) (completionRepo, error) {
	owner, name, _ := strings.Cut(c.repo, "/")
	args := []string{"graphql", "-f", "query=" + query, "-f", "owner=" + owner, "-f", "name=" + name, "-F", "number=" + n.String()}
	response, err := decode[struct {
		Errors json.RawMessage
		Data   struct{ Repository completionRepo }
	}](c.gh(ctx, append(args, fields...)...))
	if err != nil {
		return completionRepo{}, err
	}
	if len(response.Errors) > 0 {
		var errs []json.RawMessage
		if err := json.Unmarshal(response.Errors, &errs); err != nil || errs == nil || len(errs) != 0 {
			return completionRepo{}, errors.New("GraphQL returned errors or partial data")
		}
	}
	return response.Data.Repository, nil
}

func (c Client) completionTimeline(ctx context.Context, n Number) (completionStamp, []completionEvent, error) {
	var stamp completionStamp
	var events []completionEvent
	var fields []string
	var expected int
	cursors := make(map[string]bool)
	for {
		r, err := c.completionQuery(ctx, n, completionTimelineQuery, fields...)
		if err != nil {
			return completionStamp{}, nil, err
		}
		current, err := r.stamp(c.repo, n)
		if err != nil {
			return completionStamp{}, nil, err
		}
		p := r.Issue.TimelineItems
		total, more, err := p.page()
		if err != nil {
			return completionStamp{}, nil, err
		}
		if fields == nil {
			stamp, expected = current, total
		}
		if stamp != current || expected != total {
			return completionStamp{}, nil, errors.New("issue or timeline count changed during pagination")
		}
		if len(p.Nodes) == 0 {
			return completionStamp{}, nil, errors.New("missing closure events")
		}
		if cursors[p.PageInfo.EndCursor] {
			return completionStamp{}, nil, errors.New("closure timeline repeated a cursor")
		}
		cursors[p.PageInfo.EndCursor] = true
		events = append(events, p.Nodes...)
		if len(events) > total || more != (len(events) < total) {
			return completionStamp{}, nil, errors.New("incomplete closure timeline pagination")
		}
		if !more {
			return stamp, events, nil
		}
		fields = []string{"-f", "cursor=" + p.PageInfo.EndCursor}
	}
}

func effectiveCompletion(stamp completionStamp, events []completionEvent) (completionEvent, error) {
	seen := make(map[string]bool)
	var previous completionEvent
	want := "ClosedEvent"
	for _, e := range events {
		if e.Kind != want || e.Closable != stamp.Issue.IssueIdentity || e.ID == "" || seen[e.ID] ||
			!e.CreatedAt.After(previous.CreatedAt) {
			return completionEvent{}, errors.New("missing, conflicting or unordered close/reopen events")
		}
		seen[e.ID] = true
		if want == "ClosedEvent" {
			if !e.Closer.Present {
				return completionEvent{}, errors.New("closure event missing its closer field")
			}
			if c := e.Closer.Value; c != nil && c.Kind != "PullRequest" && c.Kind != "Commit" && c.Kind != "ProjectV2" {
				return completionEvent{}, errors.New("closure event has unknown closer type")
			}
			want = "ReopenedEvent"
		} else {
			want = "ClosedEvent"
		}
		previous = e
	}
	if previous.Kind != "ClosedEvent" || previous.StateReason != "COMPLETED" || !previous.CreatedAt.Equal(stamp.Issue.ClosedAt) {
		return completionEvent{}, errors.New("latest issue event does not match the completed closure")
	}
	c := previous.Closer.Value
	if c == nil || c.Kind != "PullRequest" || c.ID == "" || !c.Number.Valid() ||
		c.Number == stamp.Issue.Number || !c.Repository.same(stamp.Repo) {
		return completionEvent{}, errors.New("latest closure has no verified same-repository PR closer")
	}
	return previous, nil
}

func (r completionRepoKey) same(other completionRepoKey) bool {
	return r.ID == other.ID && strings.EqualFold(r.NameWithOwner, other.NameWithOwner)
}

var completionOID = regexp.MustCompile(`^[0-9a-f]{40}$`)
var completionRepositoryName = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func (r completionRepo) verifyPull(stamp completionStamp, closer completionPullRef) error {
	p := r.PullRequest
	switch {
	case p.IssueIdentity != closer.IssueIdentity || !p.Repository.same(stamp.Repo):
		return errors.New("closing PR identity does not match its independent observation")
	case p.Author.Kind != stamp.Owner.Kind || p.Author.ID != stamp.Owner.ID || !strings.EqualFold(p.Author.Login, stamp.Owner.Login):
		return errors.New("closing PR was not authored by the repository owner")
	case p.IsCrossRepository == nil || *p.IsCrossRepository || !p.HeadRepository.same(stamp.Repo):
		return errors.New("closing PR head is not verified as same-repository")
	case p.HeadRefName == "" || strings.HasPrefix(p.HeadRefName, "issue-dev/issue-"):
		return errors.New("closing PR does not have a normal-session head")
	case p.BaseRefName != stamp.DefaultRef:
		return errors.New("closing PR did not target the default branch")
	case !p.Merged || p.State != "MERGED" || p.MergedAt.IsZero() || p.MergedAt.After(stamp.Issue.ClosedAt) || !completionOID.MatchString(p.MergeCommit.OID):
		return errors.New("closing PR is not verified merged at issue closure")
	}
	refs := p.ClosingIssuesReferences
	if !refs.complete() {
		return errors.New("incomplete closing-issue references for the merged PR")
	}
	seen := make(map[string]bool)
	found := false
	for _, ref := range refs.Nodes {
		if ref.ID == "" || seen[ref.ID] || !ref.Number.Valid() || ref.Repository.ID == "" ||
			!completionRepositoryName.MatchString(ref.Repository.NameWithOwner) {
			return errors.New("invalid or ambiguous closing-issue references for the merged PR")
		}
		seen[ref.ID] = true
		if ref.IssueIdentity == stamp.Issue.IssueIdentity && ref.Repository.same(stamp.Repo) {
			found = true
		} else if ref.ID == stamp.Issue.ID || (ref.Repository.same(stamp.Repo) && ref.Number == stamp.Issue.Number) {
			return errors.New("conflicting closing-issue reference identity")
		}
	}
	if !found {
		return errors.New("merged PR does not independently reference this issue for closure")
	}
	return nil
}

func (r completionRepo) relatedPRs(stamp completionStamp, closing completionPullRef, events []completionEvent) ([]IssueIdentity, error) {
	linked, branch := r.Issue.ClosedByPullRequestsReferences, r.BranchPRs
	if !linked.complete() || !branch.complete() {
		return nil, errors.New("incomplete linked or managed-branch PR inventory")
	}
	byNumber := make(map[Number]string)
	observed := make(map[string]completionPullRef)
	found := false
	for _, inventory := range []struct {
		refs    []completionPullRef
		managed bool
	}{{linked.Nodes, false}, {branch.Nodes, true}} {
		seen := make(map[string]bool)
		for _, pr := range inventory.refs {
			if pr.ID == "" || seen[pr.ID] || !pr.Number.Valid() || pr.Repository.ID == "" ||
				!completionRepositoryName.MatchString(pr.Repository.NameWithOwner) ||
				(pr.State != "OPEN" && pr.State != "CLOSED" && pr.State != "MERGED") {
				return nil, errors.New("invalid or duplicate PR inventory entry")
			}
			seen[pr.ID] = true
			sameRepo := pr.Repository.ID == stamp.Repo.ID
			if sameRepo != strings.EqualFold(pr.Repository.NameWithOwner, stamp.Repo.NameWithOwner) ||
				(inventory.managed && (!sameRepo || pr.HeadRefName != "issue-dev/issue-"+stamp.Issue.Number.String())) {
				return nil, errors.New("contradictory PR repository or managed head in inventory")
			}
			if sameRepo {
				if id, ok := byNumber[pr.Number]; ok && id != pr.ID {
					return nil, errors.New("conflicting same-repository PR number in inventory")
				}
				byNumber[pr.Number] = pr.ID
			}
			if prior, ok := observed[pr.ID]; ok && (prior.IssueIdentity != pr.IssueIdentity ||
				!prior.Repository.same(pr.Repository) || prior.State != pr.State) {
				return nil, errors.New("conflicting related PR observations")
			}
			observed[pr.ID] = pr
			if sameRepo && pr.Number == closing.Number && !inventory.managed && pr.State == "MERGED" {
				if pr.ID != closing.ID {
					return nil, errors.New("conflicting closing PR identity in linked inventory")
				}
				found = true
			} else if pr.State != "CLOSED" || (sameRepo && pr.Number == closing.Number) {
				return nil, fmt.Errorf("competing or contradictory PR #%s in related inventory", pr.Number)
			}
		}
	}
	if !found {
		return nil, errors.New("closing PR missing from the issue's closed-by references")
	}
	for _, e := range events {
		if c := e.Closer.Value; c != nil && c.Kind == "PullRequest" {
			pr, ok := observed[c.ID]
			if !ok || pr.IssueIdentity != c.IssueIdentity || !pr.Repository.same(c.Repository) {
				return nil, fmt.Errorf("current state of historical closer PR #%s is not verified in the related inventory", c.Number)
			}
		}
	}
	prs := make([]IssueIdentity, 0, len(byNumber))
	for n, id := range byNumber {
		prs = append(prs, IssueIdentity{ID: id, Number: n})
	}
	slices.SortFunc(prs, func(a, b IssueIdentity) int { return cmp.Compare(a.Number, b.Number) })
	return prs, nil
}

// NormalCompletion reads a completed issue's effective closure and verifies
// its causal PR separately from managed-PR admission or merge policy.
func (c Client) NormalCompletion(ctx context.Context, n Number) (NormalCompletionEvidence, error) {
	if !n.Valid() || !ValidRepo(c.repo) {
		return NormalCompletionEvidence{}, errors.New("invalid normal-completion repository or issue number")
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	stamp, events, err := c.completionTimeline(ctx, n)
	if err != nil {
		return NormalCompletionEvidence{}, fmt.Errorf("normal-completion issue timeline: %w", err)
	}
	event, err := effectiveCompletion(stamp, events)
	if err != nil {
		return NormalCompletionEvidence{}, err
	}
	closer := event.Closer.Value.completionPullRef
	r, err := c.completionQuery(ctx, n, completionPullQuery, "-F", "pull="+closer.Number.String(), "-f", "head=issue-dev/issue-"+n.String())
	if err != nil {
		return NormalCompletionEvidence{}, fmt.Errorf("normal-completion PR and inventory: %w", err)
	}
	current, err := r.stamp(c.repo, n)
	if err != nil {
		return NormalCompletionEvidence{}, err
	}
	latest := r.Issue.TimelineItems
	if current != stamp || latest.TotalCount == nil || *latest.TotalCount != len(events) ||
		len(latest.Nodes) != 1 || !sameCompletionEvent(latest.Nodes[0], event) {
		return NormalCompletionEvidence{}, errors.New("issue closure or repository changed during verification")
	}
	if err := r.verifyPull(stamp, closer); err != nil {
		return NormalCompletionEvidence{}, err
	}
	prs, err := r.relatedPRs(stamp, closer, events)
	if err != nil {
		return NormalCompletionEvidence{}, err
	}
	numbers := make([]Number, len(prs))
	for i, pr := range prs {
		numbers[i] = pr.Number
	}
	return NormalCompletionEvidence{
		IssueID: stamp.Issue.ID, PR: closer.Number, PRID: closer.ID, MergeOID: r.PullRequest.MergeCommit.OID,
		RelatedPRs: numbers, RelatedPRIdentities: prs,
		Revision: NormalCompletionRevision{
			RepositoryID: stamp.Repo.ID, Repository: stamp.Repo.NameWithOwner, OwnerID: stamp.Owner.ID, OwnerLogin: stamp.Owner.Login,
			DefaultBranch: stamp.DefaultRef, ClosureEventID: event.ID, HeadBranch: r.PullRequest.HeadRefName,
			Issue: n, ClosedAt: stamp.Issue.ClosedAt.UTC(), MergedAt: r.PullRequest.MergedAt.UTC(), TimelineCount: len(events),
		},
	}, nil
}

func sameCompletionEvent(a, b completionEvent) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.StateReason == b.StateReason && a.Closable == b.Closable &&
		a.CreatedAt.Equal(b.CreatedAt) && a.Closer.Value != nil && b.Closer.Value != nil && *a.Closer.Value == *b.Closer.Value
}
