package journal

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAbandonmentPreservesJournalAndRejectsReceipts(t *testing.T) {
	dir := t.TempDir()
	job, err := OpenLockedJob(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer job.Close()
	raw := "1 done - - - 0 - [] ordinary\n"
	if err = job.WriteInitial(raw); err != nil {
		t.Fatal(err)
	}
	_, hash, err := job.AbandonableInitial()
	if err != nil {
		t.Fatal(err)
	}
	target := AbandonTarget{Base: "main", ClosedAt: "2025-01-01T00:00:00Z", IssueID: "I", Implementations: []AbandonImplementation{{Number: 2, ClosedAt: "2025-01-01T00:00:00Z", Head: "0123456789012345678901234567890123456789"}}, PRs: []uint64{2}}
	marker := Abandonment{Version: 1, Repo: "yDog-1/r", Issue: 1, Journal: hash, Target: target, Command: AbandonCommand{ID: 3, Notice: 2, Node: "N", At: "2025-01-02T00:00:00Z"}}
	if err = job.CreateAbandonment(marker); err != nil {
		t.Fatal(err)
	}
	if _, err = job.ReadAbandonment(marker.Repo, 1, target); err != nil {
		t.Fatal(err)
	}
	if err = job.CreateAbandonment(marker); err == nil {
		t.Fatal("marker overwritten")
	}
	got, err := os.ReadFile(filepath.Join(dir, InitialName()))
	if err != nil || string(got) != raw {
		t.Fatal("journal changed")
	}
	if err = os.Symlink("missing", filepath.Join(dir, "initial-completion-pending")); err != nil {
		t.Fatal(err)
	}
	if _, err = job.ReadAbandonment(marker.Repo, 1, target); err == nil {
		t.Fatal("dangling receipt accepted")
	}
}
