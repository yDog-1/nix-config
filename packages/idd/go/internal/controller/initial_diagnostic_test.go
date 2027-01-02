package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/journal"
	"idd/internal/workerprofile"
)

func TestInitialAttemptDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, child, lookup string
		code                int
		process             initialProcess
		atExit, displayed   initialPR
		state               journal.InitialState
		reason              journal.StopReason
		lookupFailsOnPoll   bool
	}{
		{"reported-check-failure", "exit 0", "none", 0, processZero, prAbsent, prAbsent, journal.Blocked, journal.NoAssociatedPR, false},
		{"nonzero-no-pr", "exit 143", "none", 143, processNonzero, prUnknown, prAbsent, journal.Started, "", false},
		{"external-termination", "kill -TERM $$", "none", 143, processSignaled, prUnknown, prAbsent, journal.Started, "", false},
		{"lookup-unavailable", "exit 0", "unavailable", 0, processZero, prUnknown, prUnknown, journal.Blocked, journal.GitHubUnavailable, false},
		{"lookup-fails-before-blocked-notice", "exit 0", "none", 0, processZero, prAbsent, prUnknown, journal.Blocked, journal.NoAssociatedPR, true},
		{"verified-pr", "exit 0", "open", 0, processZero, prFound, prFound, journal.Done, "", false},
		{"not-started", "", "none", 127, processNotStarted, prUnknown, prAbsent, journal.Blocked, journal.AttemptLimit, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			e := Engine{State: filepath.Join(root, "state"), Runtime: filepath.Join(root, "runtime"), Repo: "yDog-1/example", Stdout: os.Stdout, Stderr: os.Stderr}
			bin := filepath.Join(root, "bin")
			clone := filepath.Join(root, "github.com", e.Repo)
			for _, dir := range []string{e.State, e.Runtime, bin, clone} {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			writeManualCompletionFile(t, filepath.Join(e.State, "enabled"), "")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("FIXTURE", root)
			t.Setenv("LOOKUP", tc.lookup)
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
			t.Setenv("GIT_CONFIG_COUNT", "1")
			t.Setenv("GIT_CONFIG_KEY_0", "url."+clone+".insteadOf")
			url := "https://github.com/" + e.Repo + ".git"
			t.Setenv("GIT_CONFIG_VALUE_0", url)
			for _, args := range [][]string{
				{"init", "-b", "main"}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "fixture"},
				{"remote", "add", "origin", url},
			} {
				if _, err := git(t.Context(), clone, args...); err != nil {
					t.Fatal(err)
				}
			}
			bash, err := exec.LookPath("bash")
			if err != nil {
				t.Fatal(err)
			}
			writeManualCompletionFile(t, filepath.Join(bin, "ghq"), "#!"+bash+"\nprintf '%s\\n' \"$FIXTURE\"\n")
			pi := filepath.Join(bin, "pi")
			if tc.child != "" {
				writeManualCompletionFile(t, pi, "#!"+bash+"\nprintf 'run\\n' >> \"$FIXTURE/ran\"\nprintf 'Check failed: PRIVATE-OUTPUT /fixture/host/path\\n'\n"+tc.child+"\n")
			}
			e.WorkerProfiles = map[workerprofile.Role]workerprofile.Command{workerprofile.Implementation: {Executable: pi}}
			runtime := os.Getenv("IDD_TEST_RUNTIME")
			if runtime == "" {
				runtime = "../../../runtime"
			}
			helper, err := os.ReadFile(filepath.Join(runtime, "start-pi.py"))
			if err != nil {
				t.Fatal(err)
			}
			writeManualCompletionFile(t, filepath.Join(e.Runtime, "start-pi.py"), string(helper))
			writeManualCompletionFile(t, filepath.Join(e.Runtime, "go-adapter.sh"), `
case "$6" in
initial-prs) echo '[]' ;;
issue_dependencies) echo '{"ready":true}' ;;
issue_snapshot)
  if [[ "$5" != observer && ( -f "$FIXTURE/ran" || -f "$FIXTURE/reconciling" ) ]]; then
    case "$LOOKUP" in
    unavailable) exit 1 ;;
    open) echo '{"owned":true,"open":true,"hasPR":true,"eligible":true,"base":"main","implementation":"open","closedImplementationPRs":[]}'; exit 0 ;;
    esac
  fi
  echo '{"owned":true,"open":true,"hasPR":false,"eligible":true,"base":"main","implementation":"none","closedImplementationPRs":[]}' ;;
issue_comments) if [[ -f "$FIXTURE/comment" ]]; then
  jq -Rs '[{id:123,user:{login:"yDog-1",type:"User"},body:.}]' "$FIXTURE/comment"
else echo '[]'; fi ;;
post_issue_comment|update_issue_comment)
  printf '%s' "$8" > "$FIXTURE/comment"
  printf '%s\n' "$6" >> "$FIXTURE/writes" ;;
*) exit 1 ;;
esac
`)
			ctx := t.Context()
			attempts := 1
			if tc.child == "" {
				attempts = journal.InitialAttempts
				if err := os.MkdirAll(e.initialJob(7), 0700); err != nil {
					t.Fatal(err)
				}
				writeManualCompletionFile(t, filepath.Join(e.initialJob(7), journal.InitialName()), "2 started exited - - 0 - [] ordinary\n")
			}
			plan, code := e.PlanInitial(ctx, 7, 0)
			if code != 0 {
				t.Fatalf("plan: %d", code)
			}
			if code := e.RunWorker(ctx, "issue", 7, "issue", "7", plan.Dispatch, 0); code != tc.code {
				t.Fatalf("worker code: got %d, want %d", code, tc.code)
			}
			writeManualCompletionFile(t, filepath.Join(root, "reconciling"), "")
			if tc.lookupFailsOnPoll {
				t.Setenv("LOOKUP", "unavailable")
			}
			if code := e.ReconcileInitial(ctx); code != 0 {
				t.Fatalf("reconcile code: %d", code)
			}
			read := func(path string) string {
				t.Helper()
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return string(raw)
			}
			job, err := journal.OpenLockedJob(plan.Job)
			if err != nil {
				t.Fatal(err)
			}
			r, err := job.ReadInitial()
			id, d := readInitialDiagnostic(job, r.Initial)
			job.Close()
			if err != nil || r.State != tc.state || r.Reason != tc.reason || r.Attempts != attempts || (r.State == journal.Started && !r.Exited) {
				t.Fatalf("unexpected decision: %+v, %v", r, err)
			}
			stage := "pi-exec"
			if tc.child == "" {
				stage = "launch"
			}
			if id == "" || d.Process != tc.process || d.PRAtExit != tc.atExit || d.Stage != stage || d.Checkpoint != "worktree-prepared" {
				t.Fatalf("unexpected diagnostic: %+v", d)
			}
			status := read(filepath.Join(root, "comment"))
			for _, field := range []string{"Piの終了状況: `" + string(tc.process) + "`", "対応PRの照合結果: `" + string(tc.displayed) + "`", "検証済みチェックポイント: `worktree-prepared`"} {
				if !strings.Contains(status, field) {
					t.Errorf("status missing %q: %s", field, status)
				}
			}
			history := filepath.Join(plan.Job, "initial-diagnostic-"+id+".json")
			first := read(history)
			if strings.Contains(status+first, "PRIVATE-OUTPUT") || strings.Contains(status+first, "Check failed") || strings.Contains(status+first, "/fixture/host/path") {
				t.Fatal("worker output was copied or mistaken for a verified checkpoint")
			}
			writes := read(filepath.Join(root, "writes"))
			if tc.lookupFailsOnPoll {
				if strings.Contains(status, "対応するPRがまだありません。") {
					t.Error("blocked notice presents the old stop reason as a current lookup")
				}
				if d.ReconciledPR != "" || writes != "post_issue_comment\nupdate_issue_comment\n" {
					t.Fatalf("lookup failure must leave history intact and update the existing notice once: %+v, writes %q", d, writes)
				}
			}
			e.RunWorker(ctx, "issue", 7, "issue", "7", plan.Dispatch, 0)
			if code := e.ReconcileInitial(ctx); code != 0 {
				t.Fatalf("duplicate reconcile code: %d", code)
			}
			if read(history) != first || read(filepath.Join(root, "writes")) != writes {
				t.Fatal("duplicate dispatch or reconciliation repeated a write")
			}
			if tc.child != "" && read(filepath.Join(root, "ran")) != "run\n" {
				t.Fatal("stale dispatch repeated worker execution")
			}
			if tc.lookup == "unavailable" {
				t.Setenv("LOOKUP", "open")
				if code := e.ReconcileInitial(ctx); code != 0 {
					t.Fatalf("reconcile recovered lookup: %d", code)
				}
				if raw := read(history); !strings.Contains(raw, `"pr_at_exit":"unverifiable"`) || !strings.Contains(raw, `"reconciled_pr":"confirmed"`) {
					t.Fatalf("lost the exit-time observation: %s", raw)
				}
			}
			if tc.name == "reported-check-failure" {
				if code := e.RetryInitial(ctx, 7); code != 0 {
					t.Fatalf("explicit retry: %d", code)
				}
				retry, code := e.PlanInitial(ctx, 7, 0)
				if code != 0 || retry.Attempts != 0 {
					t.Fatalf("retry plan: %+v, %d", retry, code)
				}
				if code := e.RunWorker(ctx, "issue", 7, "issue", "7", retry.Dispatch, 0); code != 0 {
					t.Fatalf("retry worker: %d", code)
				}
				if read(history) != first || read(filepath.Join(plan.Job, initialDiagnosticCurrent)) == id+"\n" {
					t.Fatal("explicit retry overwrote attempt history")
				}
			}
		})
	}
}
