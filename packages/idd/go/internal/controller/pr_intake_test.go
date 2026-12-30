package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"idd/internal/github"
)

func TestPRPlanPriorityAndDispatch(t *testing.T) {
	state := t.TempDir()
	e := Engine{State: state, Repo: "yDog-1/repo"}
	ctx := context.Background()
	snapshot := `{"number":7,"issue":4,"trusted":true,"state":"OPEN","head":"h","headRef":"branch","base":"main","baseOid":"b","repair":"r","review":"v","mergeReady":true}`
	policy := func(context.Context, string, github.Number, string, github.Number) (string, error) {
		return `{"reason":"admit","reservation":{"index":2}}`, nil
	}
	p, code := e.planPR(ctx, 7, snapshot, policy)
	if code != 0 || p.Role != "issue" || p.ID != 4 || p.Event != eventDigest("pr:7:repair:r") || p.Dispatch != eventDigest(p.Event+`:["h","branch","main","b"]:2`) {
		t.Fatalf("repair: %+v %d", p, code)
	}
	if err := os.MkdirAll(filepath.Dir(p.Record), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.Record, []byte("3 started\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p, code = e.planPR(ctx, 7, snapshot, policy)
	if code != 0 || p.Role != "pr" || p.Event != eventDigest("review:v") {
		t.Fatalf("review: %+v %d", p, code)
	}
}
func TestMalformedReviewJournalDoesNotAuthorizeReplay(t *testing.T) {
	e := Engine{State: t.TempDir(), Repo: "yDog-1/repo"}
	snapshot := `{"number":7,"trusted":true,"state":"OPEN","head":"h","headRef":"branch","base":"main","baseOid":"b","review":"v"}`
	job := filepath.Join(e.State, "jobs", e.Repo, "pr-7")
	if err := os.MkdirAll(job, 0700); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(job, eventDigest("review:v")+".event")
	for _, tc := range []struct {
		content  string
		selected bool
	}{
		{"1\nstarted\n", false},
		{"1 started\n", true},
	} {
		if err := os.WriteFile(record, []byte(tc.content), 0600); err != nil {
			t.Fatal(err)
		}
		p, code := e.planPR(context.Background(), 7, snapshot, nil)
		if (code == 0) != tc.selected || (tc.selected && p.Attempts != 1) {
			t.Fatalf("%q: selected %+v with code %d", tc.content, p, code)
		}
		if actual, err := os.ReadFile(record); err != nil || string(actual) != tc.content {
			t.Fatalf("journal changed: %q, %v", actual, err)
		}
	}
}

func TestPRPlanDoesNotOpenNonRegularMergeReceipt(t *testing.T) {
	e := Engine{State: t.TempDir(), Repo: "yDog-1/repo"}
	job := filepath.Join(e.State, "jobs", e.Repo, "pr-7")
	if err := os.MkdirAll(job, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(job, eventDigest("review:v")+".event.merge")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	result := make(chan int, 1)
	go func() {
		_, code := e.planPR(context.Background(), 7, `{"number":7,"trusted":true,"state":"OPEN","review":"v","mergeReady":true}`, nil)
		result <- code
	}()
	select {
	case code := <-result:
		if code != 2 {
			t.Fatalf("non-regular receipt selected, status %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("read blocked on a FIFO")
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("FIFO was not preserved: %v", err)
	}
}

func TestPRPlanSavedDeliveryAndGates(t *testing.T) {
	e := Engine{State: t.TempDir(), Repo: "yDog-1/repo"}
	ctx := context.Background()
	policy := func(context.Context, string, github.Number, string, github.Number) (string, error) {
		return "", errors.New("unavailable")
	}
	snap := `{"number":7,"trusted":true,"state":"OPEN","head":"h","headRef":"x","base":"m","baseOid":"b","review":"v"}`
	job := filepath.Join(e.State, "jobs", e.Repo, "pr-7")
	if err := os.MkdirAll(job, 0700); err != nil {
		t.Fatal(err)
	}
	ev := eventDigest("review:v")
	saved := `{"event":"` + ev + `","head":"h","headRef":"x","base":"m","baseOid":"b"}`
	if err := os.WriteFile(filepath.Join(job, "review-result.pending"), []byte(saved), 0600); err != nil {
		t.Fatal(err)
	}
	p, code := e.planPR(ctx, 7, snap, policy)
	if code != 0 || !p.DeliveryOnly || p.Event != eventDigest("deliver-review:"+ev) {
		t.Fatalf("delivery: %+v %d", p, code)
	}
	_, code = e.planPR(ctx, 7, strings.Replace(snap, `"OPEN"`, `"MERGED"`, 1), policy)
	if code != 3 {
		t.Fatalf("merged: %d", code)
	}
	_, code = e.planPR(ctx, 7, strings.Replace(snap, `"trusted":true`, `"trusted":false`, 1), policy)
	if code != 1 {
		t.Fatalf("untrusted: %d", code)
	}
	if err := os.WriteFile(filepath.Join(job, "review-result.pending"), []byte(`{"event":"bad"}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, code = e.planPR(ctx, 7, snap, policy)
	if code != 2 {
		t.Fatalf("bad saved: %d", code)
	}
}
func TestPRPlanRepairPolicyCalledWithoutSignal(t *testing.T) {
	e := Engine{State: t.TempDir(), Repo: "yDog-1/repo"}
	called := false
	policy := func(_ context.Context, _ string, _ github.Number, signal string, _ github.Number) (string, error) {
		called = true
		if signal != "" {
			t.Fatal(signal)
		}
		return "", errors.New("failed")
	}
	_, code := e.planPR(context.Background(), 7, `{"number":7,"issue":4,"trusted":true,"state":"OPEN"}`, policy)
	if !called || code != 2 {
		t.Fatalf("called %v code %d", called, code)
	}
}
