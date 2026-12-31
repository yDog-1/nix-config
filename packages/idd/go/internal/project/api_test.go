package project

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func ptr[T any](v T) *T { return &v }
func page[T any](nodes ...T) connection[T] {
	if nodes == nil {
		nodes = []T{}
	}
	return connection[T]{Nodes: nodes, PageInfo: pageInfo{HasNextPage: ptr(false)}}
}

func issueFixture(r Ref, state string, labels ...label) rawIssue {
	return rawIssue{Ref: r, State: state, Author: &login{Login: "yDog-1", Type: "User"}, Labels: page(labels...), SubIssues: page[Ref](), BlockedBy: page[dependency](), ClosedByPullRequestsReferences: page[rawPR]()}
}

type fakeItem struct {
	ID, Status, Details string
	Archived            bool
}
type boardFixture struct {
	t                                      *testing.T
	items                                  map[string]fakeItem
	reads, rateHits, grantReads            int
	failPermissions, partial, partialGrant bool
}

func (b *boardFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.reads++
	var q struct {
		Query     string
		Variables map[string]any
	}
	if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer test-only" || json.NewDecoder(r.Body).Decode(&q) != nil {
		b.t.Error("unexpected request")
		w.WriteHeader(400)
		return
	}
	emit := func(data any) {
		if err := json.NewEncoder(w).Encode(map[string]any{"data": data}); err != nil {
			b.t.Error(err)
		}
	}
	node := func(data any) { emit(map[string]any{"node": data}) }
	meta := func() map[string]any {
		return map[string]any{"id": "Board", "owner": map[string]any{"__typename": "User", "login": "yDog-1"}, "public": false, "closed": false}
	}
	kelpi := ref("Kelpi", "K", 7)
	parent := ref("Kelpi", "Parent", 8)
	sibling := ref("Kelpi", "Sibling", 10)
	switch {
	case !strings.HasPrefix(q.Query, "query(") && !strings.HasPrefix(q.Query, "query ("):
		b.t.Error("attempted a non-read request")
		w.WriteHeader(http.StatusBadRequest)
	case strings.Contains(q.Query, "fields(first:"):
		if b.failPermissions {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		m := meta()
		ops := []map[string]string{}
		for _, id := range []string{"b", "w", "c", "a", "r", "u", "alt"} {
			ops = append(ops, map[string]string{"id": id})
		}
		m["fields"] = page(map[string]any{"id": "Status", "name": "Status", "dataType": "SINGLE_SELECT", "options": ops}, map[string]any{"id": "Details", "name": "idd details", "dataType": "TEXT"})
		node(m)
	case strings.Contains(q.Query, "items(first:"):
		// The existing managed item is deliberately placed on page two.
		values := []map[string]any{}
		if q.Variables["after"] == nil {
			p := page(map[string]any{"id": "draft", "content": map[string]any{"__typename": "DraftIssue"}})
			p.PageInfo = pageInfo{HasNextPage: ptr(true), EndCursor: "items2"}
			node(map[string]any{"items": p})
			return
		}
		for id, i := range b.items {
			var f Ref
			typ := "Issue"
			switch id {
			case "K":
				f = kelpi
			case "Parent":
				f = parent
			case "H":
				f = ref("herdr-kt", "H", 7)
			case "G":
				f = ref("ghron", "G", 7)
			case "N":
				f = ref("nix-config", "N", 7)
			case "P":
				f = ref("nix-config", "P", 12)
				typ = "PullRequest"
			case "C":
				f = ref("nix-config", "C", 9)
			case "M":
				f = ref("not-managed", "M", 4)
			default:
				b.t.Errorf("unexpected fixture id %s", id)
			}
			x := map[string]any{"id": i.ID, "isArchived": i.Archived, "content": map[string]any{"__typename": typ, "id": f.ID, "number": f.Number, "repository": f.Repository}}
			if i.Status != "" {
				x["status"] = map[string]any{"optionId": i.Status, "field": map[string]any{"id": "Status"}}
			}
			if i.Details != "" {
				x["details"] = map[string]any{"text": i.Details, "field": map[string]any{"id": "Details"}}
			}
			values = append(values, x)
		}
		node(map[string]any{"items": page(values...)})
	case strings.Contains(q.Query, "issues(first:"):
		name, _ := q.Variables["name"].(string)
		if name == "ghron" && b.rateHits == 0 {
			b.rateHits++
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(429)
			return
		}
		if name == "nix-config" && b.partial {
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": nil}, "errors": []map[string]string{{"type": "FORBIDDEN", "message": "private details not for logging"}}})
			return
		}
		var p connection[rawIssue]
		switch name {
		case "Kelpi":
			if q.Variables["after"] == nil {
				i := issueFixture(kelpi, "OPEN")
				i.Parent = &parent
				p = page(i)
				p.PageInfo = pageInfo{HasNextPage: ptr(true), EndCursor: "open2"}
			} else {
				i := issueFixture(parent, "OPEN", label{"agent:autopilot"})
				i.SubIssues = page(kelpi, sibling)
				s := issueFixture(sibling, "OPEN")
				s.Parent = &parent
				p = page(i, s)
			}
		case "herdr-kt":
			i := issueFixture(ref(name, "H", 7), "OPEN", label{"agent:ready"})
			i.BlockedBy = page(dependency{Ref: kelpi, State: "OPEN"})
			p = page(i)
		case "ghron":
			p = page(issueFixture(ref(name, "G", 7), "OPEN"))
		case "nix-config":
			p = page(issueFixture(ref(name, "N", 7), "OPEN"))
		default:
			b.t.Error("unexpected repository")
		}
		emit(map[string]any{"repository": map[string]any{"nameWithOwner": "yDog-1/" + name, "defaultBranchRef": map[string]any{"name": "main"}, "issues": p}})
	case strings.Contains(q.Query, "userContentEdits(first:"):
		b.grantReads++
		if q.Variables["name"] != "Kelpi" || q.Variables["number"] != float64(8) {
			b.t.Error("wrong queue parent lookup")
		}
		author := map[string]any{"__typename": "User", "login": "yDog-1"}
		child := func(r Ref) map[string]any {
			return map[string]any{"id": r.ID, "number": r.Number, "state": "OPEN", "author": author, "repository": map[string]any{"nameWithOwner": "yDog-1/Kelpi"}}
		}
		emit(map[string]any{"repository": map[string]any{"nameWithOwner": "yDog-1/Kelpi", "issue": map[string]any{
			"id": parent.ID, "number": parent.Number, "state": "OPEN", "author": author,
			"body":   "## Issue-dev autopilot\n\n```issue-dev\n- #7: repo-only\n```\n\nPrivate fixture text",
			"editor": nil, "lastEditedAt": nil, "includesCreatedEdit": false,
			"userContentEdits": map[string]any{"totalCount": 0, "pageInfo": map[string]bool{"hasPreviousPage": false, "hasNextPage": b.partialGrant}, "nodes": []any{}},
			"labels":           map[string]any{"totalCount": 1, "pageInfo": map[string]bool{"hasNextPage": false}, "nodes": []map[string]string{{"name": "agent:autopilot"}}},
			"subIssues":        map[string]any{"totalCount": 2, "pageInfo": map[string]bool{"hasNextPage": false}, "nodes": []any{child(kelpi), child(sibling)}},
		}}})
	case strings.Contains(q.Query, "issue(number:"):
		name, _ := q.Variables["name"].(string)
		if name != "nix-config" || q.Variables["number"] != float64(9) {
			b.t.Error("unexpected tracked issue")
		}
		i := issueFixture(ref(name, "C", 9), "CLOSED")
		i.StateReason = "COMPLETED"
		emit(map[string]any{"repository": map[string]any{"issue": i}})
	case strings.Contains(q.Query, "pullRequests(first:"):
		name, _ := q.Variables["name"].(string)
		p := page[rawPR]()
		if name == "nix-config" {
			p = page(rawPR{Ref: ref(name, "P", 12), State: "OPEN", IsDraft: ptr(false), HeadRefName: "issue-dev/issue-7", HeadRepository: &struct{ NameWithOwner string }{"yDog-1/" + name}, BaseRefName: "main", HeadRefOid: strings.Repeat("a", 40), Author: &login{Login: "yDog-1"}})
		}
		emit(map[string]any{"repository": map[string]any{"nameWithOwner": "yDog-1/" + name, "pullRequests": p}})
	default:
		b.t.Errorf("unexpected query %s", q.Query)
		w.WriteHeader(400)
	}
}

type observerFixture struct{}

func (observerFixture) Tracks(Config) (Tracks, error) { return Tracks{}, nil }
func (observerFixture) Sample()                       {}
func (observerFixture) Issue(i Issue) Evidence {
	if i.ID == "G" {
		return Evidence{Unknown, "stale"}
	}
	return i.Work
}
func (observerFixture) Pull(rawPR, []Issue) Evidence { return Evidence{} }

func TestProjectAPIPlan(t *testing.T) {
	ctx := context.Background()
	c := mockConfig()
	f := &boardFixture{t: t, items: map[string]fakeItem{
		"K": {ID: "item_K", Status: "w"},
		"M": {ID: "item_M", Status: "r"},
		"C": {ID: "item_C", Status: "c", Archived: true},
	}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	runtime := os.Getenv("IDD_TEST_RUNTIME")
	if runtime == "" {
		runtime = "../../../runtime"
	}
	gh := New("test-only", runtime)
	gh.g.client = srv.Client()
	gh.g.endpoint = srv.URL
	var retries int
	gh.g.pause = func(_ context.Context, d time.Duration) error {
		if d != time.Second {
			t.Fatalf("unexpected retry duration %v", d)
		}
		retries++
		return nil
	}
	var out strings.Builder
	run := func() error {
		out.Reset()
		return ReportPlan(ctx, c, gh, observerFixture{}, &out, true)
	}
	c.Enabled = false
	if err := run(); err != nil || f.reads != 0 || out.Len() != 0 {
		t.Fatalf("disabled did not no-op: %v", err)
	}
	c.Enabled = true
	c.DryRun = ptr(false)
	if err := run(); err != errWriteIsolation || f.reads != 0 {
		t.Fatalf("write attempt did not fail closed before API reads: %v", err)
	}
	if err := gh.g.read(ctx, "unexpected", `mutation{__typename}`, nil, nil); err == nil || f.reads != 0 {
		t.Fatalf("non-read operation reached the API: %v", err)
	}
	c.DryRun = nil
	f.failPermissions = true
	if err := run(); err == nil || out.Len() != 0 {
		t.Fatalf("insufficient read permission produced a plan: %v", err)
	}
	f.failPermissions = false
	f.partial = true
	if err := run(); err == nil || out.Len() != 0 || strings.Contains(err.Error(), "private details") {
		t.Fatalf("partial snapshot: %v", err)
	}
	f.partial = false
	c.Options[Waiting] = "bad-option"
	if err := run(); err == nil || out.Len() != 0 {
		t.Fatalf("unrecognized option produced a plan: %v", err)
	}
	c.Options[Waiting] = "w"
	reads := f.grantReads
	if err := run(); err != nil || retries != 1 || f.grantReads != reads+1 {
		t.Fatalf("dry-run, retry or shared grant lookup: %v, %d, %d", err, retries, f.grantReads-reads)
	}
	first := out.String()
	for _, want := range []string{"plan: update yDog-1/Kelpi Issue #7", "plan: add yDog-1/herdr-kt Issue #7", "plan: add yDog-1/nix-config PR #12", "Parent: https://github.com/yDog-1/Kelpi/issues/8", "7 card changes planned (read-only)", "yDog-1/Kelpi Issue #7 waiting: verified owner parent grant", "yDog-1/Kelpi Issue #10 backlog: queued under an owner parent; no verified grant"} {
		if !strings.Contains(first, want) {
			t.Fatalf("missing %q in %s", want, first)
		}
	}
	if strings.Contains(first, "plan: update yDog-1/nix-config Issue #9") || strings.Contains(first, "not-managed") || strings.Contains(first, "Private fixture text") {
		t.Fatal("planned a change to an archived or unrelated card")
	}
	if err := run(); err != nil || out.String() != first {
		t.Fatalf("same board snapshot did not produce the same plan: %v", err)
	}
	f.partialGrant = true
	if err := run(); err != nil || !strings.Contains(out.String(), "yDog-1/Kelpi Issue #7 unknown: owner parent grant could not be verified") {
		t.Fatalf("incomplete grant was not reported: %v\n%s", err, out.String())
	}
	f.partialGrant = false
	// Simulate a fresh read of a card added outside idd since the last plan.
	f.items["H"] = fakeItem{ID: "item_H", Status: "w", Details: "waiting: unfinished prerequisite\nBlocked by: https://github.com/yDog-1/Kelpi/issues/7"}
	if err := run(); err != nil || !strings.Contains(out.String(), "6 card changes planned (read-only)") {
		t.Fatalf("did not re-read Project membership and values: %v\n%s", err, out.String())
	}
	c.Options[Waiting] = "alt"
	c.Include = []State{Waiting}
	if err := run(); err != nil || !strings.Contains(out.String(), "3 card changes planned (read-only)") || !strings.Contains(out.String(), "plan: update yDog-1/herdr-kt Issue #7") {
		t.Fatalf("mapping/filter did not affect only the plan: %v\n%s", err, out.String())
	}
}

func TestPaginationRejectsRepeatedCursor(t *testing.T) {
	_, err := collect(nil, func(any) (connection[int], error) {
		return connection[int]{Nodes: []int{1}, PageInfo: pageInfo{HasNextPage: ptr(true), EndCursor: "loop"}}, nil
	})
	if err == nil {
		t.Fatal("repeated cursor was treated as a complete read")
	}
}
