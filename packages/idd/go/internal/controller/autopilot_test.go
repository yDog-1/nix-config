package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"idd/internal/github"
)

type autopilotFixture struct {
	issue github.Issue
	grant github.ParentGrant
	ready bool
	err   error
}

func (f autopilotFixture) Issue(context.Context, github.Number) (github.Issue, error) {
	return f.issue, nil
}

func (f autopilotFixture) ParentGrant(context.Context, github.Number) (github.ParentGrant, error) {
	return f.grant, nil
}

func (f autopilotFixture) DependenciesReady(context.Context, github.Number) (bool, error) {
	return f.ready, f.err
}

func TestVerifyAutopilot(t *testing.T) {
	const repo = "yDog-1/widget"
	const parent, child github.Number = 50, 2
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "enabled"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*autopilotFixture)
		want   bool
	}{
		{"exact direct child and ready dependencies", func(*autopilotFixture) {}, true},
		{"child with associated PR", func(f *autopilotFixture) { f.issue.HasPR = true }, false},
		{"closed child", func(f *autopilotFixture) { f.issue.Open = false }, false},
		{"not a leaf", func(f *autopilotFixture) { f.issue.Leaf = false }, false},
		{"wrong owner", func(f *autopilotFixture) { f.issue.Owned = false }, false},
		{"no direct parent", func(f *autopilotFixture) { f.issue.Parent = nil }, false},
		{"misidentified parent", func(f *autopilotFixture) { f.grant.ID = "other" }, false},
		{"wrong child identity", func(f *autopilotFixture) { f.grant.Children[0].ID = "other" }, false},
		{"incomplete dependencies", func(f *autopilotFixture) { f.ready = false }, false},
		{"failed dependency read", func(f *autopilotFixture) { f.err = errors.New("unavailable") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := autopilotFixture{
				issue: github.Issue{ID: "child", Owned: true, Open: true, Leaf: true, Parent: &github.IssueIdentity{ID: "parent", Number: parent}},
				grant: github.ParentGrant{ID: "parent", Children: []github.IssueIdentity{{ID: "child", Number: child}}},
				ready: true,
			}
			tc.change(&fixture)
			if got := VerifyAutopilot(context.Background(), fixture, state, repo, parent, child); got != tc.want {
				t.Errorf("VerifyAutopilot = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestVerifyAutopilotRejectsUnverifiableAbandonment(t *testing.T) {
	const repo = "yDog-1/widget"
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "enabled"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	job := filepath.Join(state, "jobs", repo, "issue-2")
	if err := os.MkdirAll(job, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing-record", filepath.Join(job, "initial-abandoned")); err != nil {
		t.Fatal(err)
	}
	// A nil API also ensures the decision doesn't read GitHub at all.
	if VerifyAutopilot(context.Background(), nil, state, repo, 50, 2) {
		t.Fatal("a dangling abandonment marker must not authorize work")
	}
}
