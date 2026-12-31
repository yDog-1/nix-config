package github

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const completionRepoFields = `"id":"repo-id","nameWithOwner":"yDog-1/example","owner":{"__typename":"User","id":"owner-id","login":"yDog-1"},"defaultBranchRef":{"name":"main"}`
const completionIssueFields = `"id":"issue-104","number":104,"state":"CLOSED","stateReason":"COMPLETED","closedAt":"2026-12-30T23:45:28Z"`
const completionEventFixture = `{"__typename":"ClosedEvent","id":"close-104","createdAt":"2026-12-30T23:45:28Z","stateReason":"COMPLETED","closable":{"id":"issue-104","number":104},"closer":{"__typename":"PullRequest","id":"pr-114","number":114,"repository":{"id":"repo-id","nameWithOwner":"yDog-1/example"}}}`
const completionTimelineFixture = `{"data":{"repository":{` + completionRepoFields + `,"issue":{` + completionIssueFields + `,"timelineItems":{"totalCount":1,"pageInfo":{"hasNextPage":false,"endCursor":"cursor-1"},"nodes":[` + completionEventFixture + `]}}}}}`
const completionPullFixture = `{"data":{"repository":{` + completionRepoFields + `,
"issue":{` + completionIssueFields + `,"timelineItems":{"totalCount":1,"nodes":[` + completionEventFixture + `]},
"closedByPullRequestsReferences":{"totalCount":2,"pageInfo":{"hasNextPage":false,"endCursor":"links-end"},"nodes":[
  {"id":"pr-114","number":114,"state":"MERGED","repository":{"id":"repo-id","nameWithOwner":"yDog-1/example"}},
  {"id":"pr-98","number":98,"state":"CLOSED","repository":{"id":"repo-id","nameWithOwner":"yDog-1/example"}}]}},
"branchPRs":{"totalCount":1,"pageInfo":{"hasNextPage":false,"endCursor":"branch-end"},"nodes":[
  {"id":"pr-103","number":103,"state":"CLOSED","headRefName":"issue-dev/issue-104","repository":{"id":"repo-id","nameWithOwner":"yDog-1/example"}}]},
"pullRequest":{"id":"pr-114","number":114,"state":"MERGED","merged":true,"mergedAt":"2026-12-30T23:45:27Z","author":{"__typename":"User","id":"owner-id","login":"yDog-1"},
  "repository":{"id":"repo-id","nameWithOwner":"yDog-1/example"},"headRepository":{"id":"repo-id","nameWithOwner":"yDog-1/example"},
  "isCrossRepository":false,"headRefName":"refactor/idd-go","baseRefName":"main","mergeCommit":{"oid":"aac4876e80529131148f0a8af8ba8aee395f0295"},
  "closingIssuesReferences":{"totalCount":1,"pageInfo":{"hasNextPage":false,"endCursor":"closing-end"},"nodes":[{"id":"issue-104","number":104,"repository":{"id":"repo-id","nameWithOwner":"yDog-1/example"}}]}}}}}`

func completionClient(t *testing.T, timeline, next, pull string) Client {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("timeline", timeline, 0o600)
	write("next", next, 0o600)
	write("pull", pull, 0o600)
	write("gh", `#!/bin/sh
set -eu
[ "$1 $2" = 'api graphql' ] || exit 90
case "$*" in
  *mutation*) exit 91;;
esac
case "$*" in
  *'query NormalCompletionTimeline('*' -f owner=yDog-1 -f name=example -F number=104 -f cursor=cursor-1') exec cat "$FIXTURES/next";;
  *'query NormalCompletionTimeline('*' -f owner=yDog-1 -f name=example -F number=104') exec cat "$FIXTURES/timeline";;
  *'query NormalCompletionPull('*' -f owner=yDog-1 -f name=example -F number=104 -F pull=114 -f head=issue-dev/issue-104') exec cat "$FIXTURES/pull";;
  *) exit 92;;
esac
`, 0o700)
	t.Setenv("FIXTURES", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	c, err := New("yDog-1/example", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNormalCompletionHistoricMerge(t *testing.T) {
	c := completionClient(t, completionTimelineFixture, "", completionPullFixture)
	got, err := c.NormalCompletion(t.Context(), 104)
	if err != nil {
		t.Fatalf("historical closing event should establish completion: %v", err)
	}
	if got.IssueID != "issue-104" || got.PR != 114 || got.PRID != "pr-114" || got.MergeOID != "aac4876e80529131148f0a8af8ba8aee395f0295" {
		t.Fatalf("unexpected completion: %+v", got)
	}
	if len(got.RelatedPRs) != 3 || got.RelatedPRs[0] != 98 || got.RelatedPRs[1] != 103 || got.RelatedPRs[2] != 114 {
		t.Fatalf("incomplete lock inventory: %v", got.RelatedPRs)
	}
	if r := got.Revision; r.RepositoryID != "repo-id" || r.OwnerID != "owner-id" || r.DefaultBranch != "main" ||
		r.ClosureEventID != "close-104" || r.ClosedAt.IsZero() || r.MergedAt.IsZero() {
		t.Fatalf("incomplete receipt revision: %+v", r)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var fromReceipt NormalCompletionEvidence
	if err := json.Unmarshal(raw, &fromReceipt); err != nil || !got.Equal(fromReceipt) {
		t.Fatalf("normal-completion proof did not survive receipt serialization: %s, %v", raw, err)
	}
}

const olderCompletionEvent = `{"__typename":"ClosedEvent","id":"old-close-104","createdAt":"2026-12-29T23:45:28Z","stateReason":"COMPLETED","closable":{"id":"issue-104","number":104},"closer":null}`
const olderPRCloser = `{"__typename":"PullRequest","id":"pr-101","number":101,"repository":{"id":"repo-id","nameWithOwner":"yDog-1/example"}}`
const reopenedCompletionEvent = `{"__typename":"ReopenedEvent","id":"reopen-104","createdAt":"2026-12-30T00:00:00Z","closable":{"id":"issue-104","number":104}}`

func paginatedCompletion(t *testing.T, latest string) (first, next, pull string) {
	t.Helper()
	timeline := replaceFixture(t, completionTimelineFixture, `"totalCount":1`, `"totalCount":3`)
	first = replaceFixture(t, timeline, `"hasNextPage":false`, `"hasNextPage":true`)
	first = replaceFixture(t, first, completionEventFixture, olderCompletionEvent)
	next = replaceFixture(t, timeline, `"endCursor":"cursor-1"`, `"endCursor":"cursor-2"`)
	next = replaceFixture(t, next, completionEventFixture, reopenedCompletionEvent+","+latest)
	pull = replaceFixture(t, completionPullFixture, `"totalCount":1`, `"totalCount":3`)
	return first, next, pull
}

func TestNormalCompletionUsesLatestClosureAcrossPages(t *testing.T) {
	first, next, pull := paginatedCompletion(t, completionEventFixture)
	c := completionClient(t, first, next, pull)
	got, err := c.NormalCompletion(t.Context(), 104)
	if err != nil || got.PR != 114 || len(got.RelatedPRs) != 3 {
		t.Fatalf("expected effective PR #114 after reopening, got %+v, %v", got, err)
	}
	again, err := c.NormalCompletion(t.Context(), 104)
	if err != nil || !got.Equal(again) {
		t.Fatalf("unchanged evidence did not compare equal: %+v, %v", again, err)
	}
	changed := replaceFixture(t, completionEventFixture, `"id":"close-104"`, `"id":"new-close-104"`)
	first, next, pull = paginatedCompletion(t, changed)
	pull = replaceFixture(t, pull, completionEventFixture, changed)
	c = completionClient(t, first, next, pull)
	again, err = c.NormalCompletion(t.Context(), 104)
	if err != nil || got.Equal(again) {
		t.Fatalf("different effective closure compared equal: %+v, %v", again, err)
	}
}

func TestNormalCompletionRejectsUnverifiedHistoricalPR(t *testing.T) {
	first, next, pull := paginatedCompletion(t, completionEventFixture)
	first = replaceFixture(t, first, `"closer":null`, `"closer":`+olderPRCloser)
	c := completionClient(t, first, next, pull)
	got, err := c.NormalCompletion(t.Context(), 104)
	if !got.Equal(NormalCompletionEvidence{}) || err == nil || !strings.Contains(err.Error(), "current state of historical closer PR #101") {
		t.Fatalf("unverified historical PR produced evidence: %+v, %v", got, err)
	}
}

func TestNormalCompletionRejectsStalePRClosure(t *testing.T) {
	manual := replaceFixture(t, completionEventFixture,
		`{"__typename":"PullRequest","id":"pr-114","number":114,"repository":{"id":"repo-id","nameWithOwner":"yDog-1/example"}}`, `null`)
	for _, tc := range []struct{ name, latest string }{
		{"manual closure", manual},
		{"unrelated commit closure", replaceFixture(t, manual, `"closer":null`, `"closer":{"__typename":"Commit"}`)},
		{"ambiguous closure", replaceFixture(t, completionEventFixture, `"id":"close-104"`, `"id":"old-close-104"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, next, pull := paginatedCompletion(t, tc.latest)
			first = replaceFixture(t, first, `"closer":null`, `"closer":`+olderPRCloser)
			c := completionClient(t, first, next, pull)
			if got, err := c.NormalCompletion(t.Context(), 104); err == nil || got.PR != 0 || len(got.RelatedPRs) != 0 {
				t.Fatalf("stale closure produced evidence: %+v, %v", got, err)
			}
		})
	}
}

func TestNormalCompletionRejectsIncompleteOrConflictingEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, response, old, new, missing string
	}{
		{"unclosed issue", "timeline", `"state":"CLOSED"`, `"state":"OPEN"`, "closed as completed"},
		{"not completed", "timeline", `"stateReason":"COMPLETED"`, `"stateReason":"NOT_PLANNED"`, "closed as completed"},
		{"wrong issue event", "timeline", `"closable":{"id":"issue-104"`, `"closable":{"id":"issue-105"`, "conflicting"},
		{"wrong closer repository", "timeline", `"number":114,"repository":{"id":"repo-id"`, `"number":114,"repository":{"id":"another-repo"`, "PR closer"},
		{"unscoped reference", "timeline", `"__typename":"ClosedEvent"`, `"__typename":"CrossReferencedEvent"`, "conflicting"},
		{"partial GraphQL data", "timeline", `{"data":`, `{"errors":[{"message":"server error"}],"data":`, "partial data"},
		{"missing pagination flag", "timeline", `"hasNextPage":false,`, ``, "connection page"},
		{"truncated timeline", "timeline", `"totalCount":1`, `"totalCount":2`, "incomplete closure timeline"},
		{"open closing PR", "pull", `"state":"MERGED","merged":true`, `"state":"OPEN","merged":false`, "verified merged"},
		{"unmerged closing PR", "pull", `"merged":true`, `"merged":false`, "verified merged"},
		{"wrong target branch", "pull", `"baseRefName":"main"`, `"baseRefName":"other"`, "default branch"},
		{"managed closing PR", "pull", `"headRefName":"refactor/idd-go"`, `"headRefName":"issue-dev/issue-104"`, "normal-session head"},
		{"wrong actor ID", "pull", `"author":{"__typename":"User","id":"owner-id"`, `"author":{"__typename":"User","id":"different-user"`, "repository owner"},
		{"wrong head repository", "pull", `"headRepository":{"id":"repo-id"`, `"headRepository":{"id":"other-repo"`, "same-repository"},
		{"missing fork answer", "pull", `"isCrossRepository":false,`, ``, "same-repository"},
		{"wrong independently-read PR", "pull", `"pullRequest":{"id":"pr-114"`, `"pullRequest":{"id":"pr-115"`, "PR identity"},
		{"merged after closure", "pull", `"mergedAt":"2026-12-30T23:45:27Z"`, `"mergedAt":"2026-12-30T23:45:29Z"`, "verified merged"},
		{"wrong reverse issue", "pull", `"nodes":[{"id":"issue-104","number":104`, `"nodes":[{"id":"issue-105","number":105`, "independently reference"},
		{"incomplete reverse references", "pull", `"hasNextPage":false,"endCursor":"closing-end"`, `"hasNextPage":true,"endCursor":"closing-end"`, "incomplete closing-issue"},
		{"changed closure", "pull", `"id":"close-104"`, `"id":"different-close-104"`, "changed during verification"},
		{"missing branch inventory", "pull", `"branchPRs":`, `"unused":`, "incomplete linked or managed-branch"},
		{"truncated branch inventory", "pull", `"hasNextPage":false,"endCursor":"branch-end"`, `"hasNextPage":true,"endCursor":"branch-end"`, "incomplete linked or managed-branch"},
		{"competing managed PR", "pull", `"number":103,"state":"CLOSED"`, `"number":103,"state":"OPEN"`, "competing"},
		{"competing linked PR", "pull", `"number":98,"state":"CLOSED"`, `"number":98,"state":"MERGED"`, "competing"},
		{"inconsistent linked PR", "pull", `"id":"pr-114","number":114,"state":"MERGED","repository"`, `"id":"other-pr","number":114,"state":"MERGED","repository"`, "conflicting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timeline, pull := completionTimelineFixture, completionPullFixture
			if tc.response == "timeline" {
				timeline = replaceFixture(t, timeline, tc.old, tc.new)
			} else {
				pull = replaceFixture(t, pull, tc.old, tc.new)
			}
			c := completionClient(t, timeline, "", pull)
			got, err := c.NormalCompletion(t.Context(), 104)
			if !got.Equal(NormalCompletionEvidence{}) || err == nil || !strings.Contains(err.Error(), tc.missing) {
				t.Fatalf("wanted no evidence and error containing %q; got %+v, %v", tc.missing, got, err)
			}
		})
	}
}

func replaceFixture(t *testing.T, input, old, new string) string {
	t.Helper()
	if !strings.Contains(input, old) {
		t.Fatalf("fixture does not contain %q", old)
	}
	return strings.Replace(input, old, new, 1)
}
