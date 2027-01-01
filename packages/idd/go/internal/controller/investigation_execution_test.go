package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"idd/internal/github"
	"idd/internal/investigator"
)

type executionFixture struct {
	github.Client
	ready, owner bool
	reads        int
	alter        func(*github.Issue)
}

func (f *executionFixture) Issue(ctx context.Context, n github.Number) (github.Issue, error) {
	f.reads++
	issue, err := f.Client.Issue(ctx, n)
	if f.alter != nil {
		f.alter(&issue)
	}
	return issue, err
}

func (f *executionFixture) DependenciesReady(context.Context, github.Number) (bool, error) {
	return f.ready, nil
}

func (f *executionFixture) OwnerAccount(context.Context) (bool, error) { return f.owner, nil }

func TestInvestigationExecutionAdmission(t *testing.T) {
	const repo, number = "yDog-1/example", 42
	state, runtime := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "enabled"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	script := `issue_snapshot() { printf '%s\n' '{"investigation":"requested","issueId":"fixture","owned":true,"open":true}'; }` + "\n"
	if err := os.WriteFile(filepath.Join(runtime, "github.sh"), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	client, err := github.New(repo, runtime, state, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*InvestigationExecution, *executionFixture)
		reads  int
		want   error
	}{
		{"matching admission still needs an executor", func(*InvestigationExecution, *executionFixture) {}, 2, investigator.ErrUnavailable},
		{"not allowed", func(c *InvestigationExecution, _ *executionFixture) { c.Allowlist = nil }, 0, errInvestigationNotAdmitted},
		{"unapproved issue", func(c *InvestigationExecution, _ *executionFixture) { c.Approval.Issue++ }, 0, errInvestigationNotAdmitted},
		{"unapproved repository", func(c *InvestigationExecution, _ *executionFixture) { c.Approval.Repo += "2" }, 0, errInvestigationNotAdmitted},
		{"dependency blocked", func(_ *InvestigationExecution, f *executionFixture) { f.ready = false }, 1, errInvestigationNotAdmitted},
		{"account mismatch", func(_ *InvestigationExecution, f *executionFixture) { f.owner = false }, 1, errInvestigationNotAdmitted},
		{"wrong author", func(_ *InvestigationExecution, f *executionFixture) {
			f.alter = func(i *github.Issue) { i.Owned = false }
		}, 1, errInvestigationNotAdmitted},
		{"closed", func(_ *InvestigationExecution, f *executionFixture) {
			f.alter = func(i *github.Issue) { i.Open = false }
		}, 1, errInvestigationNotAdmitted},
		{"conflicting label", func(_ *InvestigationExecution, f *executionFixture) {
			f.alter = func(i *github.Issue) { i.Investigation = github.Conflict }
		}, 1, errInvestigationNotAdmitted},
		{"associated PR", func(_ *InvestigationExecution, f *executionFixture) {
			f.alter = func(i *github.Issue) { i.HasPR = true }
		}, 1, errInvestigationNotAdmitted},
		{"fresh snapshot unavailable", func(_ *InvestigationExecution, f *executionFixture) {
			f.alter = func(i *github.Issue) {
				if f.reads == 2 {
					*i = github.Issue{}
				}
			}
		}, 2, errInvestigationNotAdmitted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := InvestigationExecution{Allowlist: []string{repo}, Approval: investigator.Approval{Repo: repo, Issue: number}}
			fixture := executionFixture{Client: client, owner: true, ready: true}
			tc.change(&cfg, &fixture)
			got, err := ExecuteInvestigation(context.Background(), &fixture, cfg, state, number, "fixture")
			if got != (investigator.Result{}) || !errors.Is(err, tc.want) || fixture.reads != tc.reads {
				t.Fatalf("execute: got %+v, %v, %d reads", got, err, fixture.reads)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(state, "jobs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("execution unexpectedly touched jobs state: %v", err)
	}
}
