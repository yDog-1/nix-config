package controller

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"idd/internal/github"
	"idd/internal/statedir"
)

type receiptGitHub struct {
	client github.Client
	posts  int
}

func (g *receiptGitHub) InvestigationQueue(context.Context) ([]github.Number, error) {
	return []github.Number{210}, nil
}
func (g *receiptGitHub) Issue(ctx context.Context, n github.Number) (github.Issue, error) {
	return g.client.Issue(ctx, n)
}
func (g *receiptGitHub) DependenciesReady(context.Context, github.Number) (bool, error) {
	return true, nil
}
func (g *receiptGitHub) OwnerAccount(context.Context) (bool, error) { return true, nil }
func (g *receiptGitHub) Comments(context.Context, github.Number) ([]github.Comment, error) {
	return nil, nil
}
func (g *receiptGitHub) PostStatus(context.Context, github.Number, string) error {
	g.posts++
	return nil
}
func (g *receiptGitHub) PatchStatus(context.Context, int64, string) error {
	return errors.New("unexpected patch")
}

func TestInvestigationReceiptCancellation(t *testing.T) {
	for _, mode := range []string{"disabled", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			state := t.TempDir()
			unrelated := filepath.Join(state, "jobs", "yDog-1", "repo", "investigation-209", "create-attempted")
			if err := os.MkdirAll(filepath.Dir(unrelated), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(unrelated, []byte("existing receipt"), 0600); err != nil {
				t.Fatal(err)
			}
			assertUnrelatedReceipt := func(stage string) {
				t.Helper()
				contents, err := os.ReadFile(unrelated)
				if err != nil || string(contents) != "existing receipt" {
					t.Fatalf("unrelated receipt after %s: contents = %q, error = %v", stage, contents, err)
				}
			}
			enabledPath := filepath.Join(state, "enabled")
			if err := os.WriteFile(enabledPath, nil, 0600); err != nil {
				t.Fatal(err)
			}
			runtime := t.TempDir()
			// The real GitHub decoder preserves the raw snapshot used for freshness checks.
			script := `issue_snapshot() { printf '%s\n' '{"investigation":"requested","issueId":"issue-210"}'; }` + "\n"
			if err := os.WriteFile(filepath.Join(runtime, "github.sh"), []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			client, err := github.New("yDog-1/repo", runtime, state, "")
			if err != nil {
				t.Fatal(err)
			}
			api := &receiptGitHub{client: client}
			controller := Investigation{State: state, Repo: "yDog-1/repo", API: api, Stderr: io.Discard}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			called := false
			create := func(job *statedir.Locked, name string) error {
				if err := job.CreateReceipt(name); err != nil {
					return err
				}
				called = true
				if mode == "disabled" {
					if err := os.Remove(enabledPath); err != nil {
						t.Fatal(err)
					}
				} else {
					cancel()
				}
				return nil
			}
			if got := controller.run(ctx, create); got != 0 {
				t.Fatalf("interrupted run = %d, want 0", got)
			}
			if !called {
				t.Fatal("receipt creation was not reached")
			}
			receipt := filepath.Join(state, "jobs", "yDog-1", "repo", "investigation-210", "create-attempted")
			if _, err := os.Lstat(receipt); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("receipt after interruption: %v", err)
			}
			if api.posts != 0 {
				t.Fatalf("posts after interruption = %d", api.posts)
			}
			assertUnrelatedReceipt("interruption")
			if mode == "disabled" {
				if err := os.WriteFile(enabledPath, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if got := controller.Run(context.Background()); got != 0 {
				t.Fatalf("retry = %d, want 0", got)
			}
			if api.posts != 1 {
				t.Fatalf("posts after retry = %d, want 1", api.posts)
			}
			if info, err := os.Lstat(receipt); err != nil || !info.Mode().IsRegular() {
				t.Fatalf("receipt after retry: %v", err)
			}
			assertUnrelatedReceipt("retry")
		})
	}
}
