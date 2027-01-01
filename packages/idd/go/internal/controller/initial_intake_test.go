package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/journal"
	"idd/internal/statedir"
)

func TestInitialLock(t *testing.T) {
	e := Engine{State: t.TempDir(), Repo: "yDog-1/example"}
	first, err := e.LockInitialRepo()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.LockInitialRepo(); !errors.Is(err, statedir.ErrBusy) {
		t.Fatalf("busy: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := e.LockInitialRepo()
	if err != nil {
		t.Fatal(err)
	}
	second.Close()
}

func TestInitialLockRejectsSymlink(t *testing.T) {
	e := Engine{State: t.TempDir(), Repo: "yDog-1/example"}
	dir := filepath.Join(e.State, "jobs", e.Repo)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(dir, "initial.lock")); err != nil {
		t.Fatal(err)
	}
	if lock, err := e.LockInitialRepo(); err == nil {
		lock.Close()
		t.Fatal("accepted symlink")
	}
}

func TestInitialSlotReservations(t *testing.T) {
	e := Engine{State: t.TempDir(), Repo: "yDog-1/example"}
	lock, err := e.LockInitialRepo()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	ctx := context.Background()
	if blocker, code := e.InitialSlot(ctx, 1, 0, false, 0); blocker != 0 || code != 0 {
		t.Fatal(blocker, code)
	}
	dir := filepath.Join(e.State, "jobs", e.Repo, "issue-2")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, journal.InitialName())
	if err := os.WriteFile(file, []byte("1 started\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if blocker, code := e.InitialSlot(ctx, 1, 0, false, 0); blocker != 2 || code != 1 {
		t.Fatal(blocker, code)
	}
	if blocker, code := e.InitialSlot(ctx, 2, 0, false, 0); blocker != 0 || code != 0 {
		t.Fatal(blocker, code)
	}
	if err := os.WriteFile(file, []byte("1 complete\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if blocker, code := e.InitialSlot(ctx, 1, 0, false, 0); blocker != 0 || code != 0 {
		t.Fatal(blocker, code)
	}
	if err := os.WriteFile(filepath.Join(dir, "initial-abandoned"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, code := e.InitialSlot(ctx, 1, 0, false, 0); code != 2 {
		t.Fatal(code)
	}
	if _, code := e.InitialSlot(ctx, 2, 0, false, 0); code != 2 {
		t.Fatal(code)
	}
}

func TestDisabledDispatchDoesNothing(t *testing.T) {
	e := Engine{State: t.TempDir()}
	if code := e.DetectInitial(context.Background(), 1); code != 0 {
		t.Fatal(code)
	}
	if code := e.ScheduleInitial(context.Background()); code != 0 {
		t.Fatal(code)
	}
}

func TestPlanAndScheduleWithLocalFakes(t *testing.T) {
	root := t.TempDir()
	runtimeDir := filepath.Join(root, "runtime")
	bin := filepath.Join(root, "bin")
	for _, dir := range []string{runtimeDir, bin} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	adapter := `case "$6" in
initial-prs) echo '[]';;
initial-queue) echo '{"ready":[2,1],"parents":[]}';;
issue_snapshot) if [ "${FAKE_IMPLEMENTATION-none}" = OMIT ]; then echo '{"eligible":true,"hasPR":false}'; else printf '{"eligible":true,"hasPR":false,"implementation":"%s"}\n' "${FAKE_IMPLEMENTATION-none}"; fi;;
issue_dependencies) echo '{"ready":true}';;
*) exit 1;;
esac
`
	write := func(path, contents string) {
		if err := os.WriteFile(path, []byte(contents), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(runtimeDir, "go-adapter.sh"), adapter)
	write(filepath.Join(bin, "ghq"), "#!/bin/sh\nprintf '%s\\n' \"$FAKE_ROOT\"\n")
	write(filepath.Join(bin, "git"), "#!/bin/sh\ncase \"$*\" in *config*) echo https://github.com/yDog-1/example.git;; *) echo /tmp/fake-git;; esac\n")
	write(filepath.Join(bin, "hc"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$FAKE_CAPTURE\"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_ROOT", root)
	capture := filepath.Join(root, "capture")
	t.Setenv("FAKE_CAPTURE", capture)
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(state, "enabled"), "")
	_, api, report := reportFixture(t)
	if got, err := deliverInvestigationReport(context.Background(), api, report, state, executionIssue, reportSnapshot, mockedReport); got != ReportDelivered || err != nil || api.posts != 1 {
		t.Fatalf("report before implementation = %q %v, POSTs=%d", got, err, api.posts)
	}
	if _, err := os.Stat(filepath.Join(state, "jobs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("investigation created implementation state: %v", err)
	}
	e := Engine{State: state, Repo: "yDog-1/example", Runtime: runtimeDir, Launcher: "fake-launcher", Stdout: io.Discard, Stderr: io.Discard}
	t.Setenv("FAKE_IMPLEMENTATION", "unexpected")
	if _, code := e.PlanInitial(context.Background(), 2, 0); code != 2 {
		t.Fatalf("unknown implementation without journal: %d", code)
	}
	t.Setenv("FAKE_IMPLEMENTATION", "OMIT")
	if _, code := e.PlanInitial(context.Background(), 2, 0); code != 2 {
		t.Fatalf("missing implementation without journal: %d", code)
	}
	t.Setenv("FAKE_IMPLEMENTATION", "none")
	plan, code := e.PlanInitial(context.Background(), 2, 0)
	if code != 0 || plan.Number != 2 || plan.Attempts != 0 || plan.Event != eventDigest("initial") || plan.Dispatch != eventDigest(plan.Event+"::") {
		t.Fatalf("plan: %+v code %d", plan, code)
	}
	if code := e.ScheduleInitial(context.Background()); code != 0 {
		t.Fatalf("schedule: %d", code)
	}
	args, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "fake-launcher\nrun\nissue\nyDog-1/example\n2\nissue\n2\n"+plan.Dispatch+"\n") {
		t.Fatalf("launch arguments: %s", args)
	}
	if err := os.WriteFile(plan.Record, []byte("1 started\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, code := e.PlanInitial(context.Background(), 2, 0); code != 1 {
		t.Fatalf("uncertain start: %d", code)
	}
	if err := os.WriteFile(plan.Record, []byte("1 started exited\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_IMPLEMENTATION", "unexpected")
	if _, code := e.PlanInitial(context.Background(), 2, 0); code != 2 {
		t.Fatalf("unknown implementation with journal: %d", code)
	}
	t.Setenv("FAKE_IMPLEMENTATION", "none")
	retry, code := e.PlanInitial(context.Background(), 2, 0)
	if code != 0 || retry.Attempts != 1 || retry.Dispatch != eventDigest(retry.Event+"::1 started exited") {
		t.Fatalf("confirmed exit: %+v %d", retry, code)
	}
	if err := os.WriteFile(filepath.Join(plan.Job, "initial-abandoned"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, code := e.PlanInitial(context.Background(), 2, 0); code != 1 {
		t.Fatalf("abandoned: %d", code)
	}
}

func TestManualAuthorization(t *testing.T) {
	e := Engine{}
	for _, tc := range []struct {
		snapshot string
		want     int
	}{
		{`{"eligible":true}`, 0}, {`{"eligible":false}`, 1}, {`{}`, 2},
	} {
		if got := e.AuthorizeInitial(context.Background(), tc.snapshot, 1, 0); got != tc.want {
			t.Errorf("%s: got %d want %d", tc.snapshot, got, tc.want)
		}
	}
}

func TestInitialAbandonJournalSettlement(t *testing.T) {
	e := Engine{State: t.TempDir(), Repo: "yDog-1/example"}
	dir := filepath.Join(e.State, "jobs", e.Repo, "issue-7")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(dir, journal.InitialName())
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	nonce := strings.Repeat("a", 32)
	for _, tc := range []struct {
		record string
		want   bool
	}{
		{"1 blocked pr-closed " + nonce + " - 0 - - ordinary\n", true},
		{"1 blocked no-associated-pr " + nonce + " - 0 - - ordinary\n", false},
		{"1 done\n", true}, {"0 done\n", false}, {"1  done\n", false},
		{"1 blocked pr-closed " + nonce + " - 00 - - ordinary\n", false},
	} {
		write(journalPath, tc.record)
		if got := e.initialAbandonJournal(7); got != tc.want {
			t.Errorf("%q: %v", tc.record, got)
		}
	}
	write(journalPath, "1 done\n")
	receipt := filepath.Join(dir, "initial-start")
	write(receipt, strings.TrimSuffix(journal.InitialName(), ".event")+" 1 -\n")
	if !e.initialAbandonJournal(7) {
		t.Fatal("matching receipt")
	}
	write(receipt, "bad\n")
	if e.initialAbandonJournal(7) {
		t.Fatal("bad receipt")
	}
	os.Remove(receipt)
	if err := os.Symlink(journalPath, receipt); err != nil {
		t.Fatal(err)
	}
	if e.initialAbandonJournal(7) {
		t.Fatal("symlink receipt")
	}
	os.Remove(receipt)
	write(filepath.Join(dir, "initial-completion-pending"), "")
	if e.initialAbandonJournal(7) {
		t.Fatal("pending completion")
	}
}

func TestInitialReservationMessageVariants(t *testing.T) {
	root := t.TempDir()
	runtime := filepath.Join(root, "runtime")
	os.MkdirAll(runtime, 0700)
	adapter := `case "$6" in issue_snapshot) printf '%s\n' "$SNAPSHOT";; *) exit 1;; esac
`
	if err := os.WriteFile(filepath.Join(runtime, "go-adapter.sh"), []byte(adapter), 0700); err != nil {
		t.Fatal(err)
	}
	e := Engine{State: root, Repo: "yDog-1/example", Runtime: runtime, Stdout: io.Discard, Stderr: io.Discard}
	dir := filepath.Join(root, "jobs", e.Repo, "issue-7")
	os.MkdirAll(dir, 0700)
	os.WriteFile(filepath.Join(dir, journal.InitialName()), []byte("1 blocked pr-closed "+strings.Repeat("a", 32)+" - 0 - - ordinary\n"), 0600)
	for _, tc := range []struct {
		snapshot         string
		inventory        int
		contains, absent string
	}{
		{`{"owned":true,"implementation":"open"}`, 1, "実装 PR は Open", "/agent abandon"},
		{`{"owned":true,"open":false,"hasPR":false,"implementation":"closed","stateReason":"COMPLETED"}`, 0, "Not planned", ""},
		{`{"owned":true,"open":false,"hasPR":false,"implementation":"closed","stateReason":"NOT_PLANNED"}`, 0, "/agent abandon", "Not planned"},
		{`{"owned":true,"open":false,"hasPR":false,"implementation":"closed"}`, 1, "安全に解除", "/agent abandon"},
		{`{"owned":true,"open":true,"hasPR":false,"implementation":"closed"}`, 0, "安全に解除", "/agent abandon"},
		{`{"owned":true,"open":false,"hasPR":true,"implementation":"closed"}`, 0, "安全に解除", "/agent abandon"},
	} {
		t.Setenv("SNAPSHOT", tc.snapshot)
		body, err := e.initialReservationMessage(context.Background(), 7, 9, tc.inventory)
		if err != nil || !strings.Contains(body, tc.contains) || (tc.absent != "" && strings.Contains(body, tc.absent)) || !strings.Contains(body, "親 Issue #9") {
			t.Errorf("%q %v", body, err)
		}
	}
}

func TestScheduleReservationPacingAndCleanup(t *testing.T) {
	root := t.TempDir()
	runtime := filepath.Join(root, "runtime")
	state := filepath.Join(root, "state")
	for _, d := range []string{runtime, state} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	adapter := `printf '%s %s\n' "$6" "$7" >> "$FAKE_LOG"
case "$6" in
 initial-prs) printf '%s\n' "$PRS";;
 initial-queue) echo '{"ready":[1,2],"parents":[]}';;
 issue_snapshot) if [ "$7" = 7 ]; then echo '{"owned":true,"implementation":"open"}'; else echo '{"eligible":true,"hasPR":false,"implementation":"none"}'; fi;;
 issue_dependencies) if [ -f "$CHANGE" ]; then echo '{"ready":false}'; else echo '{"ready":true}'; fi;;
 issue_comments) if [ "$7" = 1 ] && [ -f "$COMMENTS" ]; then cat "$COMMENTS"; else echo '[]'; fi; if [ "$MUTATE" = yes ]; then : > "$CHANGE"; fi;;
 owner_account) echo yDog-1;;
 post_issue_comment|update_issue_comment) printf '%s' "$8" > "$BODY"; printf '%s %s\n' "$6" "$7" >> "$WRITES";;
 *) exit 1;; esac
`
	if err := os.WriteFile(filepath.Join(runtime, "go-adapter.sh"), []byte(adapter), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(state, "enabled"), "")
	for k, v := range map[string]string{"FAKE_LOG": "log", "COMMENTS": "comments", "CHANGE": "change", "BODY": "body", "WRITES": "writes"} {
		t.Setenv(k, filepath.Join(root, v))
	}
	t.Setenv("PRS", "[99]")
	t.Setenv("MUTATE", "no")
	e := Engine{State: state, Repo: "yDog-1/example", Runtime: runtime, Stdout: io.Discard, Stderr: io.Discard}
	if got := e.ScheduleInitial(context.Background()); got != 0 {
		t.Fatal(got)
	}
	log, _ := os.ReadFile(filepath.Join(root, "log"))
	if strings.Contains(string(log), "initial-queue") {
		t.Fatal("queue read without reservation")
	}
	blocker := filepath.Join(state, "jobs", e.Repo, "issue-7")
	os.MkdirAll(blocker, 0700)
	write(filepath.Join(blocker, journal.InitialName()), "1 started\n")
	if got := e.ScheduleInitial(context.Background()); got != 0 {
		t.Fatal(got)
	}
	writes, _ := os.ReadFile(filepath.Join(root, "writes"))
	if string(writes) != "post_issue_comment 1\n" {
		t.Fatalf("writes: %s", writes)
	}
	body, _ := os.ReadFile(filepath.Join(root, "body"))
	comments, _ := json.Marshal([]any{map[string]any{"id": 1, "body": string(body), "user": map[string]any{"login": "yDog-1", "type": "User"}}})
	write(filepath.Join(root, "comments"), string(comments))
	write(filepath.Join(root, "writes"), "")
	if got := e.ScheduleInitial(context.Background()); got != 0 {
		t.Fatal(got)
	}
	writes, _ = os.ReadFile(filepath.Join(root, "writes"))
	if string(writes) != "post_issue_comment 2\n" {
		t.Fatalf("unchanged notice: %s", writes)
	}
	write(filepath.Join(root, "writes"), "")
	os.Remove(filepath.Join(root, "comments"))
	t.Setenv("MUTATE", "yes")
	if got := e.ScheduleInitial(context.Background()); got != 0 {
		t.Fatal(got)
	}
	writes, _ = os.ReadFile(filepath.Join(root, "writes"))
	if len(writes) != 0 {
		t.Fatalf("changed authorization wrote: %s", writes)
	}
	t.Setenv("MUTATE", "no")
	os.Remove(filepath.Join(root, "change"))
	t.Setenv("PRS", "[]")
	os.Remove(filepath.Join(blocker, journal.InitialName()))
	write(filepath.Join(root, "comments"), string(comments))
	write(filepath.Join(root, "writes"), "")
	lock, err := e.LockInitialRepo()
	if err != nil {
		t.Fatal(err)
	}
	_, code := e.prepareInitialCandidate(context.Background(), 1, 0)
	lock.Close()
	if code != 0 {
		t.Fatalf("prepare: %d", code)
	}
	writes, _ = os.ReadFile(filepath.Join(root, "writes"))
	if string(writes) != "update_issue_comment 1\n" {
		t.Fatalf("clear: %s", writes)
	}
	body, _ = os.ReadFile(filepath.Join(root, "body"))
	if !strings.Contains(string(body), "予約による待機を終了") {
		t.Fatalf("clear body: %s", body)
	}
}
