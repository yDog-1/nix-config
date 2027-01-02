package controller

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"idd/internal/github"
	"idd/internal/journal"
)

func TestWorkerCancellationDuringSnapshotDoesNotConfirmExit(t *testing.T) {
	root := t.TempDir()
	runtime := filepath.Join(root, "runtime")
	state := filepath.Join(root, "state")
	for _, dir := range []string{runtime, state} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "enabled"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	script := `case "$6" in
issue_snapshot)
 if [ -f "$COUNT" ]; then : > "$WAITING"; exec sleep 30; fi
 : > "$COUNT"; echo '{"eligible":true,"hasPR":false,"implementation":"none","base":"main","closedImplementationPRs":[]}';;
initial-prs) echo '[]';;
*) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(runtime, "go-adapter.sh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COUNT", filepath.Join(root, "count"))
	waiting := filepath.Join(root, "waiting")
	t.Setenv("WAITING", waiting)
	settled := false
	e := Engine{State: state, Runtime: runtime, Repo: "yDog-1/example", Stdout: io.Discard, Stderr: io.Discard, ConfirmExit: func() { settled = true }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- e.RunWorker(ctx, "issue", 7, "", "", "", 0) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(waiting); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatal("worker did not reach second snapshot")
		}
		time.Sleep(time.Millisecond * 10)
	}
	cancel()
	if code := <-done; code != 1 || settled {
		t.Fatalf("cancelled snapshot: code=%d settled=%v", code, settled)
	}
}

func TestRunPiDistinguishesSetupFailureFromMissingAcknowledgement(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "enabled"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	e := Engine{State: root, Repo: "yDog-1/example", Stdout: io.Discard, Stderr: io.Discard}
	w := piWork{Kind: "issue", Role: "issue", ID: github.Number(7), Job: root, Tree: root}
	onExec := func() error { t.Error("unexpected exec acknowledgement"); return nil }
	code, launch, process := e.runPiObserved(t.Context(), w, "1s", startReceipt{}, nil, onExec)
	if code != 127 || launch != piNotLaunched || process != processNotStarted {
		t.Fatalf("missing executable: code=%d launch=%v process=%v", code, launch, process)
	}
	for _, name := range []string{"pi", "timeout"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!"+bash+"\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	code, launch, process = e.runPiObserved(t.Context(), w, "1s", startReceipt{}, nil, onExec)
	if code != 0 || launch != piUnconfirmed || process != processUnknown {
		t.Fatalf("helper without acknowledgement: code=%d launch=%v process=%v", code, launch, process)
	}
}

func TestWorkerLateSnapshotFailureSettlesWithoutAttempt(t *testing.T) {
	for _, kind := range []string{"issue", "pr"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			runtime := filepath.Join(root, "runtime")
			state := filepath.Join(root, "state")
			for _, dir := range []string{runtime, state} {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(state, "enabled"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			script := `case "$6" in
issue_snapshot|pr_snapshot)
 n=0; [ ! -f "$COUNT" ] || read -r n < "$COUNT"; n=$((n+1)); echo "$n" > "$COUNT"
 if [ "$n" = 2 ]; then exit 1; fi
 if [ "$6" = issue_snapshot ]; then echo '{"eligible":true,"hasPR":false,"implementation":"none","base":"main","closedImplementationPRs":[]}'; else echo '{"number":7,"trusted":true,"state":"OPEN","head":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","headRef":"topic","base":"main","baseOid":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","review":"v"}'; fi;;
initial-prs) echo '[]';;
*) exit 1;;
esac
`
			if err := os.WriteFile(filepath.Join(runtime, "go-adapter.sh"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COUNT", filepath.Join(root, "count"))
			settled := false
			e := Engine{State: state, Runtime: runtime, Repo: "yDog-1/example", Stdout: io.Discard, Stderr: io.Discard, ConfirmExit: func() { settled = true }}
			code := e.RunWorker(context.Background(), kind, 7, "", "", "", 0)
			if code != 1 || !settled {
				t.Fatalf("late snapshot: code=%d settled=%v", code, settled)
			}
			job := filepath.Join(state, "jobs", e.Repo)
			entries, err := filepath.Glob(filepath.Join(job, "*", "*.event"))
			if err != nil || len(entries) != 0 {
				t.Fatalf("attempt records: %v, %v", entries, err)
			}
			if kind == "issue" {
				if _, err := os.Stat(filepath.Join(job, "issue-7", journal.InitialName())); err == nil {
					t.Fatal("initial attempt exists")
				}
			}
			if kind == "issue" {
				if _, code := e.PlanInitial(context.Background(), 7, 0); code != 0 {
					t.Fatalf("later poll initial: %d", code)
				}
			} else {
				if _, code := e.PlanPR(context.Background(), 7, ""); code != 0 {
					t.Fatalf("later poll PR: %d", code)
				}
			}
		})
	}
}
