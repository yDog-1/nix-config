package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/journal"
)

func enableStoppedStatusDelivery(t *testing.T, f manualCompletionFixture, afterPost string) string {
	t.Helper()
	adapter := filepath.Join(f.engine.Runtime, "go-adapter.sh")
	raw, err := os.ReadFile(adapter)
	if err != nil {
		t.Fatal(err)
	}
	old := "'issue_comments 104'|'issue_comments 106')"
	replacement := "'post_issue_comment 104') printf '%s\\n' \"$8\" >> \"$IDD_FIXTURE_ROOT/status\"; " + afterPost + " ;;\n" + old
	script := strings.Replace(string(raw), old, replacement, 1)
	if script == string(raw) {
		t.Fatal("fixture adapter comments case not found")
	}
	script = strings.Replace(script, `"open":false,"hasPR":false`, `"open":false,"hasPR":true`, 1)
	writeManualCompletionFile(t, adapter, script)
	return filepath.Join(filepath.Dir(f.engine.State), "status")
}

func TestNormalCompletionDoesNotSettleStartWithoutProof(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, manualCompletionFixture) func()
	}{
		{"issue lock", func(t *testing.T, f manualCompletionFixture) func() { return holdCompletionLock(t, f.job, "lock") }},
		{"PR lock", func(t *testing.T, f manualCompletionFixture) func() {
			return holdCompletionLock(t, filepath.Join(filepath.Dir(f.job), "pr-114"), "lock")
		}},
		{"live issue worker", func(t *testing.T, f manualCompletionFixture) func() {
			t.Setenv("IDD_FIXTURE_ISSUE_TERMINALS", `{"terminals":[{"id":"worker"}]}`)
			return nil
		}},
		{"uncertain PR workers", func(t *testing.T, f manualCompletionFixture) func() {
			t.Setenv("IDD_FIXTURE_PR_TERMINALS", `{}`)
			return nil
		}},
		{"missing closure identity", func(t *testing.T, f manualCompletionFixture) func() {
			writeManualCompletionFile(t, filepath.Join(filepath.Dir(f.engine.State), "timeline.json"), `{}`)
			return nil
		}},
		{"not planned closure", func(t *testing.T, f manualCompletionFixture) func() {
			writeManualCompletionFile(t, filepath.Join(filepath.Dir(f.engine.State), "timeline.json"), strings.ReplaceAll(manualTimeline, `"stateReason":"COMPLETED"`, `"stateReason":"NOT_PLANNED"`))
			return nil
		}},
		{"wrong PR author", func(t *testing.T, f manualCompletionFixture) func() {
			writeManualCompletionFile(t, filepath.Join(filepath.Dir(f.engine.State), "pull.json"), strings.Replace(manualPull, `"author":{"__typename":"User","id":"synthetic-owner","login":"yDog-1"}`, `"author":{"__typename":"User","id":"other-owner","login":"other"}`, 1))
			return nil
		}},
		{"mismatched attempt", func(t *testing.T, f manualCompletionFixture) func() {
			path := filepath.Join(f.job, "initial-start")
			f.history[path] = strings.TrimSuffix(journal.InitialName(), ".event") + " 2 -\n"
			writeManualCompletionFile(t, path, f.history[path])
			return nil
		}},
		{"uncertain exit", func(t *testing.T, f manualCompletionFixture) func() {
			path := filepath.Join(f.job, journal.InitialName())
			f.history[path] = "1 started - - - 123 - [] ordinary\n"
			writeManualCompletionFile(t, path, f.history[path])
			return nil
		}},
		{"interrupted without confirmed exit", func(t *testing.T, f manualCompletionFixture) func() {
			path := filepath.Join(f.job, journal.InitialName())
			f.history[path] = "1 blocked worker-interrupted aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa - 123 - [] ordinary\n"
			writeManualCompletionFile(t, path, f.history[path])
			return nil
		}},
		{"competing inventory", func(t *testing.T, f manualCompletionFixture) func() {
			t.Setenv("IDD_FIXTURE_INVENTORY", `[116]`)
			return nil
		}},
		{"pending completion handoff", func(t *testing.T, f manualCompletionFixture) func() {
			writeManualCompletionFile(t, filepath.Join(f.job, "initial-completion-pending"), "")
			return nil
		}},
		{"merge handoff", func(t *testing.T, f manualCompletionFixture) func() {
			writeManualCompletionFile(t, filepath.Join(filepath.Dir(f.job), "pr-114", "review.merge"), "")
			return nil
		}},
		{"repair handoff", func(t *testing.T, f manualCompletionFixture) func() {
			writeManualCompletionFile(t, filepath.Join(f.job, "repair-114-pending.event"), "pending\n")
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newManualCompletionFixture(t)
			status := enableStoppedStatusDelivery(t, f, ":")
			journalPath := filepath.Join(f.job, journal.InitialName())
			f.history[journalPath] = "1 started exited - - 123 - [] ordinary\n"
			writeManualCompletionFile(t, journalPath, f.history[journalPath])
			start := filepath.Join(f.job, "initial-start")
			f.history[start] = strings.TrimSuffix(journal.InitialName(), ".event") + " 1 -\n"
			writeManualCompletionFile(t, start, f.history[start])
			release := tc.setup(t, f)
			f.engine.ReconcileInitial(t.Context())
			if release != nil {
				release()
			}
			if blocker, code := observeQueuedReservation(t, f.engine); blocker != stoppedIssue || code != 1 {
				t.Fatalf("unverified completion released #105: blocker #%d, status %d; log: %s", blocker, code, f.log)
			}
			if _, err := os.Lstat(filepath.Join(f.job, completionReceipt)); !os.IsNotExist(err) {
				t.Fatalf("unexpected completion receipt: %v", err)
			}
			if data, err := os.ReadFile(status); !os.IsNotExist(err) {
				t.Fatalf("unexpected stopped status: %q (%v)", data, err)
			}
			f.assertPreserved(t)
		})
	}
}

func TestNormalCompletionRechecksClosureAfterStoppedStatus(t *testing.T) {
	f := newManualCompletionFixture(t)
	status := enableStoppedStatusDelivery(t, f, `printf '{}' > "$IDD_FIXTURE_ROOT/timeline.json"`)
	path := filepath.Join(f.job, journal.InitialName())
	f.history[path] = "1 started exited - - 123 - [] ordinary\n"
	writeManualCompletionFile(t, path, f.history[path])
	start := filepath.Join(f.job, "initial-start")
	f.history[start] = strings.TrimSuffix(journal.InitialName(), ".event") + " 1 -\n"
	writeManualCompletionFile(t, start, f.history[start])
	f.engine.ReconcileInitial(t.Context())
	if data, err := os.ReadFile(status); err != nil || !strings.Contains(string(data), initialStoppedStatus) {
		t.Fatalf("stopped status not delivered: %q (%v); log: %s", data, err, f.log)
	}
	if _, err := os.Lstat(filepath.Join(f.job, completionReceipt)); !os.IsNotExist(err) {
		t.Fatalf("closure drift produced completion receipt: %v", err)
	}
	if blocker, code := observeQueuedReservation(t, f.engine); blocker != stoppedIssue || code != 1 {
		t.Fatalf("closure drift released reservation: blocker #%d, status %d", blocker, code)
	}
	f.assertPreserved(t)
}
