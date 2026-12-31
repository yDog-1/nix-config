package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/journal"
)

func TestNormalCompletionSettlesStoppedStartReceipt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		exitCode  string
		blocked   bool
		announced bool
	}{
		{"exited", "1", false, false},
		{"blocked-before-notice", "0", true, false},
		{"blocked-after-notice", "0", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newManualCompletionFixture(t)
			root := filepath.Dir(f.engine.State)
			adapter := filepath.Join(f.engine.Runtime, "go-adapter.sh")
			raw, err := os.ReadFile(adapter)
			if err != nil {
				t.Fatal(err)
			}
			script := strings.Replace(string(raw), `'issue_snapshot 104') [[ -z ${IDD_FIXTURE_SNAPSHOT_FAILURE:-} ]] || exit 1; printf '%s\n' '{"owned":true,"open":false,"hasPR":false,"eligible":false,"stateReason":"COMPLETED","implementation":"none","closedImplementationPRs":[]}' ;;`, `'issue_snapshot 104') printf '%s\n' "$IDD_FIXTURE_SNAPSHOT" ;;`, 1)
			script = strings.Replace(script, "'issue_comments 104'|'issue_comments 106')", "'post_issue_comment 104'|'update_issue_comment 123') printf '%s\\n' \"$8\" >> \"$IDD_FIXTURE_ROOT/status\" ;;\n'issue_comments 104') printf '%s\\n' \"$IDD_FIXTURE_COMMENTS\" ;;\n'issue_comments 106')", 1)
			writeManualCompletionFile(t, adapter, script)
			t.Setenv("IDD_FIXTURE_SNAPSHOT", `{"owned":true,"open":true,"hasPR":false,"eligible":true,"implementation":"none","closedImplementationPRs":[]}`)
			t.Setenv("IDD_FIXTURE_COMMENTS", `[]`)
			writeManualCompletionFile(t, filepath.Join(f.engine.Runtime, "start-pi.py"), `import os, subprocess, sys
os.set_inheritable(3, False)
child = subprocess.Popen(sys.argv[1:], close_fds=False)
os.write(3, b"started\n")
sys.exit(child.wait())
`)
			bash := filepath.Join(root, "bin", "bash")
			writeManualCompletionFile(t, filepath.Join(root, "bin", "pi"), "#!"+bash+"\nprintf 'worker ran\\n'\nexit "+tc.exitCode+"\n")

			repoLock, err := f.engine.LockInitialRepo()
			if err != nil {
				t.Fatal(err)
			}
			job, err := journal.OpenLockedJob(f.job)
			if err != nil {
				t.Fatal(err)
			}
			state := journal.Initial{Attempts: 1, State: journal.Started, Cursor: "0", ClosedPRs: []string{}, Retry: journal.Ordinary}
			if err := WriteInitial(job, state); err != nil {
				t.Fatal(err)
			}
			work := piWork{Kind: "issue", Role: "issue", Event: strings.TrimSuffix(journal.InitialName(), ".event"), Tree: root, Job: f.job, Number: stoppedIssue, ID: stoppedIssue, Attempts: 1}
			code, _ := f.engine.runPi(t.Context(), work, "10s", startReceipt{job.ReplaceReceipt, job.ReadReceipt}, nil)
			if tc.blocked && code != 0 || !tc.blocked && code != 1 {
				t.Fatalf("fake Pi exit: %d", code)
			}
			start := filepath.Join(f.job, "initial-start")
			if data, err := os.ReadFile(start); err != nil || string(data) != work.Event+" 1 -\n" {
				t.Fatalf("Pi handshake receipt: %q (%v)", data, err)
			}
			if tc.blocked {
				state, err = FinishInitial(job, state, os.Getenv("IDD_FIXTURE_SNAPSHOT"))
				if err != nil || state.State != journal.Blocked {
					t.Fatalf("finish worker: %+v (%v)", state, err)
				}
				if tc.announced {
					state.NoticeID = "123"
					if err := WriteInitial(job, state); err != nil {
						t.Fatal(err)
					}
					t.Setenv("IDD_FIXTURE_COMMENTS", `[{"id":123,"user":{"login":"yDog-1","type":"User"},"body":"stopped notice\n\n<!-- issue-dev:blocked:`+state.Nonce+` -->\n<!-- issue-dev:status:initial -->"}]`)
				}
			} else {
				state.Exited = true
				if err := WriteInitial(job, state); err != nil {
					t.Fatal(err)
				}
			}
			if err := job.Close(); err != nil {
				t.Fatal(err)
			}
			if err := repoLock.Close(); err != nil {
				t.Fatal(err)
			}
			journalPath := filepath.Join(f.job, journal.InitialName())
			journalBytes, err := os.ReadFile(journalPath)
			if err != nil {
				t.Fatal(err)
			}
			f.history[journalPath] = string(journalBytes)
			logBytes, err := os.ReadFile(filepath.Join(f.job, "last.log"))
			if err != nil || !strings.Contains(string(logBytes), "worker ran") {
				t.Fatalf("worker log %q (%v)", logBytes, err)
			}
			f.history[filepath.Join(f.job, "last.log")] = string(logBytes)
			os.Remove(filepath.Join(root, "status"))
			t.Setenv("IDD_FIXTURE_SNAPSHOT", `{"owned":true,"open":false,"hasPR":true,"eligible":false,"stateReason":"COMPLETED","implementation":"none","closedImplementationPRs":[]}`)
			if blocker, code := observeQueuedReservation(t, f.engine); blocker != stoppedIssue || code != 1 {
				t.Fatalf("before reconciliation: blocker #%d, status %d", blocker, code)
			}
			if code := f.engine.ReconcileInitial(t.Context()); code != 0 {
				t.Fatalf("reconciliation status %d: %s", code, f.log)
			}
			if blocker, code := observeQueuedReservation(t, f.engine); blocker != 0 || code != 0 {
				t.Fatalf("stopped receipt still reserves #105: blocker #%d, status %d; log: %s", blocker, code, f.log)
			}
			if _, err := os.Stat(start); !os.IsNotExist(err) {
				t.Fatalf("start receipt not settled: %v", err)
			}
			statusPath := filepath.Join(root, "status")
			status, err := os.ReadFile(statusPath)
			switch {
			case tc.announced:
				if !os.IsNotExist(err) {
					t.Fatalf("established notice was redelivered: %q (%v)", status, err)
				}
			case tc.blocked:
				if err != nil || !strings.Contains(string(status), "<!-- issue-dev:blocked:"+state.Nonce+" -->") {
					t.Fatalf("missing blocked notice: %q (%v)", status, err)
				}
				f.history[journalPath] = strings.Replace(string(journalBytes), " "+state.Nonce+" - ", " "+state.Nonce+" sent ", 1)
			default:
				if err != nil || !strings.Contains(string(status), "停止（実行終了、結果未確認）") {
					t.Fatalf("missing stopped status: %q (%v)", status, err)
				}
			}
			f.assertPreserved(t)
			receipt := filepath.Join(f.job, completionReceipt)
			first, err := os.ReadFile(receipt)
			if err != nil {
				t.Fatal(err)
			}
			if code := f.engine.ReconcileInitial(t.Context()); code != 0 {
				t.Fatalf("repeat status %d: %s", code, f.log)
			}
			second, err := os.ReadFile(receipt)
			if err != nil || string(second) != string(first) {
				t.Fatalf("completion receipt changed: %v", err)
			}
			again, err := os.ReadFile(statusPath)
			if tc.announced && !os.IsNotExist(err) || !tc.announced && (err != nil || string(again) != string(status)) {
				t.Fatalf("status delivered again: %q (%v)", again, err)
			}
			if blocker, code := observeQueuedReservation(t, f.engine); blocker != 0 || code != 0 {
				t.Fatalf("repeat reconciliation blocked #105: blocker #%d, status %d", blocker, code)
			}
			f.assertPreserved(t)
		})
	}
}
