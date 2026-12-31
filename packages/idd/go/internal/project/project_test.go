package project

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func ref(repo, id string, n int) Ref {
	var r Ref
	r.ID = id
	r.Number = n
	r.Repository.NameWithOwner = "yDog-1/" + repo
	return r
}

func TestProjection(t *testing.T) {
	parent := ref("Kelpi", "parent", 8)
	child := ref("Kelpi", "child", 7)
	blocker := ref("nix-config", "blocked", 7)
	issues := []Issue{
		{Ref: parent, Open: true, QueueParent: true, Children: []Ref{child}},
		{Ref: child, Open: true, Parent: &parent, QueuedChild: true},
		{Ref: ref("herdr-kt", "approved", 7), Open: true, Approved: true, Dependencies: []Ref{blocker}, UnresolvedDependency: true},
		{Ref: ref("ghron", "running", 7), Open: true, Work: Evidence{Implementing, "verified worker"}},
		{Ref: blocker, Open: true, Work: Evidence{Blocked, "attempt-limit"}},
		{Ref: ref("nix-config", "investigation", 8), Open: true, Work: Evidence{Investigating, "verified investigation"}},
		{Ref: ref("nix-config", "stale", 9), Open: true, Approved: true, Work: Evidence{Unknown, "stale"}},
		{Ref: ref("nix-config", "repair", 10), Open: true, PRs: []string{"P1"}},
		{Ref: ref("nix-config", "review", 11), Open: true, PRs: []string{"P2"}},
		{Ref: ref("nix-config", "complete", 12), CloseReason: "COMPLETED", PRs: []string{"P3"}},
		{Ref: ref("nix-config", "abandoned", 13), CloseReason: "NOT_PLANNED", PRs: []string{"P4"}},
		{Ref: ref("nix-config", "issue-still-open", 14), Open: true, PRs: []string{"P3"}},
	}
	pulls := map[string]Pull{
		"P1": {Ref: ref("nix-config", "P1", 50), Lifecycle: "OPEN", Work: Evidence{Repairing, "verified repair"}},
		"P2": {Ref: ref("nix-config", "P2", 51), Lifecycle: "OPEN", Review: "CHANGES_REQUESTED", CI: "FAILURE"},
		"P3": {Ref: ref("nix-config", "P3", 52), Lifecycle: "MERGED"},
		"P4": {Ref: ref("nix-config", "P4", 53), Lifecycle: "CLOSED"},
	}
	got := map[string]State{}
	for _, c := range Project(issues, pulls) {
		if got[c.ID] != "" {
			t.Fatalf("duplicate card %s", c.ID)
		}
		got[c.ID] = c.State
		if c.ID == "child" && !reflect.DeepEqual(c.Links, []string{"Parent: https://github.com/yDog-1/Kelpi/issues/8"}) {
			t.Fatal(c)
		}
		if c.ID == "review" && (!strings.Contains(c.Reason, "CI: FAILURE") || !strings.Contains(c.Reason, "review: CHANGES_REQUESTED")) {
			t.Fatal(c)
		}
	}
	want := map[string]State{"parent": Waiting, "child": Backlog, "approved": Waiting, "running": Implementing, "blocked": Blocked, "investigation": Investigating, "stale": Unknown, "repair": Repairing, "review": ReviewPending, "complete": Completed, "abandoned": Abandoned, "issue-still-open": Waiting, "P1": Repairing, "P2": ReviewPending, "P3": Completed, "P4": Abandoned}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("states %v; want %v", got, want)
	}
}

func mockConfig() Config {
	dry := true
	return Config{Version: 1, Enabled: true, DryRun: &dry, Owner: "yDog-1", ID: "Board", StatusField: "Status", DetailsField: "Details", Repos: []string{"yDog-1/Kelpi", "yDog-1/herdr-kt", "yDog-1/ghron", "yDog-1/nix-config"}, Include: []State{Backlog, Waiting, Completed, Abandoned, ReviewPending, Unknown}, Options: map[State]string{Backlog: "b", Waiting: "w", Completed: "c", Abandoned: "a", ReviewPending: "r", Unknown: "u"}}
}

func TestMappingDoesNotChangeSemanticProjection(t *testing.T) {
	i := Issue{Ref: ref("Kelpi", "same", 7), Open: true, Approved: true}
	// No public rule can inspect the source labels. A dependency wait and
	// an approved job with no verified worker apply the same status rule.
	other := i
	other.Approved = false
	other.UnresolvedDependency = true
	c := mockConfig()
	a, b := Project([]Issue{i}, nil), Project([]Issue{other}, nil)
	if plan(c, Board{}, a)[0].status != plan(c, Board{}, b)[0].status {
		t.Fatal("selection used internal eligibility")
	}
	c.Options[Waiting] = "new"
	if plan(c, Board{}, a)[0].status != "new" || a[0].State != Waiting {
		t.Fatal("mapping changed semantic state")
	}
	c.Include = []State{Completed}
	if len(plan(c, Board{}, a)) != 0 || a[0].State != Waiting {
		t.Fatal("filter changed observation")
	}
}

func TestConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), "project.json")
	c := mockConfig()
	c.DryRun = nil
	raw, _ := json.Marshal(c)
	cases := []struct {
		raw   string
		valid bool
	}{
		{string(raw), true},
		{strings.Replace(string(raw), `"dry_run":null`, `"dry_run":true`, 1), true},
		{strings.Replace(string(raw), `"dry_run":null`, `"dry_run":false`, 1), false},
		{strings.Replace(string(raw), `"version":1`, `"version":1,"external_automation_disabled":true`, 1), false},
		{strings.Replace(string(raw), `"version":1`, `"version":1,"ENABLED":true`, 1), false},
		{strings.Replace(string(raw), `"version":1`, `"version":1,"command":"noop"`, 1), false},
		{strings.Replace(string(raw), `"waiting":"w"`, `"raw-label":"w"`, 1), false},
		{strings.Replace(string(raw), `"project_id":"Board"`, `"project_id":""`, 1), false},
		{strings.Replace(string(raw), `"waiting":"w"`, `"waiting":"w","waiting":"x"`, 1), false},
	}
	for _, tt := range cases {
		if err := os.WriteFile(p, []byte(tt.raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); (err == nil) != tt.valid {
			t.Fatalf("load error %v for %s", err, tt.raw)
		}
	}
	if _, err := SelectRepos(c, []string{"yDog-1/Kelpi"}); err == nil {
		t.Fatal("allowed an unmanaged repository")
	}
}
