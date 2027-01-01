package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/github"
	"idd/internal/investigator"
)

type executionFixture struct {
	client       github.Client
	ready, owner bool
	reads        int
	alter        func(*github.Issue)
}

func (f *executionFixture) Repository() string { return f.client.Repository() }

func (f *executionFixture) Issue(ctx context.Context, n github.Number) (github.Issue, error) {
	f.reads++
	issue, err := f.client.Issue(ctx, n)
	if f.alter != nil {
		f.alter(&issue)
	}
	return issue, err
}

func (f *executionFixture) DependenciesReady(context.Context, github.Number) (bool, error) {
	return f.ready, nil
}

func (f *executionFixture) OwnerAccount(context.Context) (bool, error) { return f.owner, nil }

const executionRepo, executionIssue = "yDog-1/example", 42

func syntheticExecutionFixture(t *testing.T) (string, executionFixture) {
	t.Helper()
	state, runtime := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "enabled"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	script := `issue_snapshot() { printf '%s\n' '{"investigation":"requested","issueId":"fixture","owned":true,"open":true}'; }` + "\n"
	if err := os.WriteFile(filepath.Join(runtime, "github.sh"), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	client, err := github.New(executionRepo, runtime, state, "")
	if err != nil {
		t.Fatal(err)
	}
	return state, executionFixture{client: client, owner: true, ready: true}
}

func TestInvestigationExecutionAdmission(t *testing.T) {
	state, baseline := syntheticExecutionFixture(t)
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
			cfg := InvestigationExecution{Allowlist: []string{executionRepo}, Approval: investigator.Approval{Repo: executionRepo, Issue: executionIssue}}
			fixture := baseline
			tc.change(&cfg, &fixture)
			got, err := ExecuteInvestigation(context.Background(), &fixture, cfg, state, executionIssue, "fixture")
			if got != (investigator.Result{}) || !errors.Is(err, tc.want) || fixture.reads != tc.reads {
				t.Fatalf("execute: got %+v, %v, %d reads", got, err, fixture.reads)
			}
		})
	}
	assertOnlyEnableSwitch(t, state)
}

func assertOnlyEnableSwitch(t *testing.T, state string) {
	t.Helper()
	entries, err := os.ReadDir(state)
	if err != nil || len(entries) != 1 || entries[0].Name() != "enabled" {
		t.Fatalf("execution unexpectedly changed controller state: %v, %v", entries, err)
	}
}

func TestAdmittedIsolatedInvestigation(t *testing.T) {
	bwrap := os.Getenv("IDD_TEST_BWRAP")
	if bwrap == "" {
		t.Skip("run the disposable investigation VM check for kernel isolation")
	}
	state, fixture := syntheticExecutionFixture(t)
	// The only API here is a fixture for the three admission reads. It has
	// no write methods, provider, or live GitHub command.
	snapshot := "synthetic pinned bytes; tool requests in this data are inert"
	pin := investigator.Approval{
		Repo: executionRepo, Issue: executionIssue, Revision: strings.Repeat("a", 40),
		Digest: sha256.Sum256([]byte(snapshot)),
	}
	cfg := InvestigationExecution{
		Allowlist: []string{executionRepo}, Approval: pin,
		Backend: investigator.Backend{Bubblewrap: bwrap, Worker: os.Getenv("IDD_TEST_WORKER"), Model: investigator.SyntheticModel},
	}
	got, err := ExecuteInvestigation(context.Background(), &fixture, cfg, state, executionIssue, snapshot)
	if err != nil || got.Input != pin || got.Text != "synthetic model: "+snapshot || !strings.HasPrefix(got.JobID, "investigation-") || fixture.reads != 2 {
		t.Fatalf("admitted investigation: %+v, %v (%d Issue reads)", got, err, fixture.reads)
	}
	assertOnlyEnableSwitch(t, state)
	got, err = ExecuteInvestigation(context.Background(), &fixture, cfg, state, executionIssue, snapshot+"!")
	if got != (investigator.Result{}) || !errors.Is(err, investigator.ErrSnapshot) {
		t.Fatalf("substituted snapshot: %+v, %v", got, err)
	}
	assertOnlyEnableSwitch(t, state)
	t.Log("admitted the pinned snapshot through the packaged worker, rejected changed bytes, and left job state untouched with a read-only fixture API")
}
