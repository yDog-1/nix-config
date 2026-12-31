package project

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
	return rawIssue{Ref: r, State: state, Author: &login{Login: "yDog-1"}, Labels: page(labels...), SubIssues: page[Ref](), BlockedBy: page[dependency](), ClosedByPullRequestsReferences: page[rawPR]()}
}

type fakeItem struct {
	ID, Content, Status, Details, OwnerField string
	Archived                                 bool
}
type boardFixture struct {
	t                                                  *testing.T
	items                                              map[string]fakeItem
	reads, adds, updates, rateHits                     int
	failPermissions, enabledWorkflow, partial, loseAdd bool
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
		return map[string]any{"id": "Board", "owner": map[string]any{"__typename": "User", "login": "yDog-1"}, "public": false, "closed": false, "viewerCanUpdate": !b.failPermissions}
	}
	kelpi := ref("Kelpi", "K", 7)
	parent := ref("Kelpi", "Parent", 8)
	switch {
	case strings.HasPrefix(q.Query, "mutation"):
		if q.Variables["project"] != "Board" {
			b.t.Error("wrong mutation project")
		}
		switch {
		case strings.Contains(q.Query, "addProjectV2ItemById"):
			id, _ := q.Variables["content"].(string)
			if id == "" {
				b.t.Error("empty mutation content")
			}
			b.adds++
			if b.items[id].ID != "" {
				b.t.Error("attempted duplicate add")
			}
			b.items[id] = fakeItem{ID: "item_" + id, Content: id, OwnerField: "preserve"}
			if b.loseAdd {
				b.loseAdd = false
				w.WriteHeader(502)
				return
			}
			emit(map[string]any{"addProjectV2ItemById": map[string]any{"item": map[string]any{"id": "item_" + id, "content": map[string]any{"id": id}}}})
		case strings.Contains(q.Query, "updateProjectV2ItemFieldValue"):
			b.updates++
			item, _ := q.Variables["item"].(string)
			id := strings.TrimPrefix(item, "item_")
			i := b.items[id]
			if i.ID == "" || i.Archived {
				b.t.Error("updated unknown or archived item")
			}
			value, _ := q.Variables["value"].(map[string]any)
			switch q.Variables["field"] {
			case "Status":
				i.Status, _ = value["singleSelectOptionId"].(string)
				if i.Status == "" {
					b.t.Error("missing option")
				}
			case "Details":
				i.Details, _ = value["text"].(string)
				if i.Details == "" {
					b.t.Error("missing details")
				}
			default:
				b.t.Error("attempted to update owner field")
			}
			b.items[id] = i
			emit(map[string]any{"updateProjectV2ItemFieldValue": map[string]any{"projectV2Item": map[string]any{"id": i.ID}}})
		default:
			b.t.Error("unexpected mutation")
			w.WriteHeader(400)
		}
	case strings.Contains(q.Query, "fields(first:"):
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
	case strings.Contains(q.Query, "workflows(first:"):
		m := meta()
		m["workflows"] = page(map[string]any{"id": "W", "enabled": b.enabledWorkflow})
		node(m)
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
				i.SubIssues = page(kelpi)
				p = page(i)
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

func TestProjectAPIReconciliation(t *testing.T) {
	ctx := context.Background()
	c := mockConfig()
	f := &boardFixture{t: t, items: map[string]fakeItem{
		"K": {ID: "item_K", Status: "w", OwnerField: "mine"},
		"M": {ID: "item_M", Status: "r", OwnerField: "manual unrelated"},
		"C": {ID: "item_C", Status: "c", OwnerField: "completed history", Archived: true},
	}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	gh := New("test-only")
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
	run := func() error { return Reconcile(ctx, c, gh, observerFixture{}, io.Discard, false) }
	c.Enabled = false
	if err := run(); err != nil || f.reads != 0 {
		t.Fatalf("disabled accessed API: %v", err)
	}
	c.Enabled = true
	f.failPermissions = true
	if err := run(); err == nil || f.adds+f.updates != 0 {
		t.Fatalf("credential should fail closed: %v", err)
	}
	f.failPermissions = false
	f.enabledWorkflow = true
	if err := run(); err == nil || f.adds+f.updates != 0 {
		t.Fatalf("enabled workflow should fail closed: %v", err)
	}
	f.enabledWorkflow = false
	f.partial = true
	if err := run(); err == nil || f.adds+f.updates != 0 || strings.Contains(err.Error(), "private details") {
		t.Fatalf("partial snapshot: %v", err)
	}
	f.partial = false
	c.DryRun = nil
	if err := run(); err != nil || f.adds+f.updates != 0 || retries != 1 {
		t.Fatalf("dry-run or retry: %v, %d", err, retries)
	}
	c.DryRun = ptr(false)
	c.Options[Waiting] = "bad-option"
	if err := run(); err == nil || f.adds+f.updates != 0 {
		t.Fatalf("unrecognized option should fail closed: %v", err)
	}
	c.Options[Waiting] = "w"
	f.loseAdd = true
	if err := run(); err == nil || f.adds != 1 || f.updates != 0 {
		t.Fatalf("uncertain add was retried or ignored: %v, %d, %d", err, f.adds, f.updates)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"K": "b", "Parent": "w", "H": "w", "G": "u", "N": "r", "P": "r", "C": "c", "M": "r"} {
		if f.items[id].Status != want {
			t.Fatalf("%s: %s, want %s", id, f.items[id].Status, want)
		}
	}
	if f.adds != 5 || f.items["M"].Details != "" || f.items["C"].Details != "" || f.items["K"].OwnerField != "mine" {
		t.Fatalf("unexpected item changes: %+v", f.items)
	}
	if !strings.Contains(f.items["K"].Details, "Parent: https://github.com/yDog-1/Kelpi/issues/8") {
		t.Fatal(f.items["K"].Details)
	}
	adds, updates := f.adds, f.updates
	if err := run(); err != nil || f.adds != adds || f.updates != updates {
		t.Fatalf("repeat poll did not converge: %v", err)
	}
	c.Options[Waiting] = "alt"
	c.Include = []State{Waiting}
	if err := run(); err != nil || f.adds != adds || f.updates != updates+2 || f.items["H"].Status != "alt" || f.items["G"].Status != "u" {
		t.Fatalf("mapping/filter did not affect only projected updates: %v", err)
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
