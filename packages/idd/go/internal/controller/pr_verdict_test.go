package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type verdictFake struct {
	enabled     bool
	mergeChecks []bool
	snapshot    string
	snapshotErr error
	mergeErr    error
	mergeCalls  int
	mergePath   string
	wroteSent   bool
	writeErr    error
	writes      int
	calls       []string
	lastBody    string
}

func (f *verdictFake) Enabled() bool { return f.enabled }
func (f *verdictFake) MergeEnabled() bool {
	if len(f.mergeChecks) == 0 {
		return true
	}
	v := f.mergeChecks[0]
	f.mergeChecks = f.mergeChecks[1:]
	return v
}
func (f *verdictFake) Snapshot(context.Context, int) (json.RawMessage, error) {
	f.calls = append(f.calls, "snapshot")
	return json.RawMessage(f.snapshot), f.snapshotErr
}
func (f *verdictFake) Comments(context.Context, int) (json.RawMessage, error) {
	f.calls = append(f.calls, "comments")
	return json.RawMessage(`[]`), nil
}
func (f *verdictFake) PostComment(_ context.Context, _ int, body string) error {
	f.lastBody = body
	f.calls = append(f.calls, "write")
	f.writes++
	return f.writeErr
}
func (f *verdictFake) UpdateComment(_ context.Context, _ string, _ string) error {
	f.calls = append(f.calls, "write")
	f.writes++
	return f.writeErr
}
func (f *verdictFake) Merge(_ context.Context, _ int, _ string) (json.RawMessage, error) {
	f.mergeCalls++
	b, _ := os.ReadFile(f.mergePath)
	f.wroteSent = strings.Contains(string(b), `"status":"sent"`)
	return json.RawMessage(`{"merged":true}`), f.mergeErr
}
func (f *verdictFake) Log(string, ...any) {}

const testHead = "0123456789012345678901234567890123456789"
const testEvent = "0123456789012345678901234567890123456789012345678901234567890123"

func snap() string {
	return `{"trusted":true,"state":"OPEN","draft":false,"mergeReady":true,"repair":null,"issue":7,"head":"` + testHead + `","base":"main","baseOid":"base","headRef":"feature","review":"review"}`
}
func setup(t *testing.T) (ReviewTransaction, *verdictFake) {
	t.Helper()
	dir := t.TempDir()
	f := &verdictFake{enabled: true, snapshot: snap(), mergePath: filepath.Join(dir, "event.merge")}
	return ReviewTransaction{IO: f, Repo: "owner/repo", Number: 42, Job: dir, Record: filepath.Join(dir, "event"), ResultFile: filepath.Join(dir, "review-result.pending")}, f
}
func proposal(t *testing.T, tx ReviewTransaction) {
	t.Helper()
	s, _ := parseObject([]byte(snap()))
	if err := writeVerdict(tx.Record+".merge", s, "proposed"); err != nil {
		t.Fatal(err)
	}
}
func TestMergePersistsBeforeSinglePUTAndNeverRetries(t *testing.T) {
	tx, f := setup(t)
	proposal(t, tx)
	f.mergeErr = errors.New("lost response")
	if err := tx.TryMerge(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.mergeCalls != 1 || !f.wroteSent {
		t.Fatalf("merge calls=%d sent before PUT=%v", f.mergeCalls, f.wroteSent)
	}
	if err := tx.TryMerge(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.mergeCalls != 1 {
		t.Fatal("retried uncertain PUT")
	}
}
func TestMergeGatesAndDisableAfterSent(t *testing.T) {
	for _, tc := range []struct {
		name, snapshot string
		checks         []bool
		wantStatus     string
	}{{"changed", strings.Replace(snap(), `"issue":7`, `"issue":8`, 1), nil, "proposed"}, {"untrusted", strings.Replace(snap(), `"trusted":true`, `"trusted":false`, 1), nil, "proposed"}, {"disabled after sent", snap(), []bool{true, true, false}, "proposed"}} {
		t.Run(tc.name, func(t *testing.T) {
			tx, f := setup(t)
			proposal(t, tx)
			f.snapshot = tc.snapshot
			f.mergeChecks = tc.checks
			if e := tx.TryMerge(context.Background()); e != nil {
				t.Fatal(e)
			}
			b, _ := os.ReadFile(tx.Record + ".merge")
			if f.mergeCalls != 0 || !strings.Contains(string(b), `"status":"`+tc.wantStatus+`"`) {
				t.Fatalf("calls %d record %s", f.mergeCalls, b)
			}
		})
	}
}
func TestReviewPendingAndStaleDelivery(t *testing.T) {
	tx, f := setup(t)
	if e := tx.StageReviewResult(json.RawMessage(snap()), testEvent, 1, testHead, "REVIEW-RESULT "+testHead+" NO-FINDINGS"); e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile(tx.ResultFile)
	if e != nil {
		t.Fatal(e)
	}
	if e = tx.FinishSavedReview(raw, 3); e != nil {
		t.Fatal(e)
	}
	event, e := os.ReadFile(filepath.Join(tx.Job, testEvent+".event"))
	if e != nil || string(event) != "1 done result "+testHead+"\n" {
		t.Fatalf("event %q %v", event, e)
	}
	f.writeErr = errors.New("network")
	if e = tx.DeliverReviewResult(context.Background()); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(tx.ResultFile); e != nil {
		t.Fatal("lost pending result", e)
	}
	if strings.Join(f.calls, ",") != "comments,snapshot,write" {
		t.Fatal(f.calls)
	}
	f.snapshot = strings.Replace(snap(), testHead, strings.Repeat("f", 40), 1)
	if e = tx.DeliverReviewResult(context.Background()); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(tx.ResultFile); !os.IsNotExist(e) {
		t.Fatal("stale pending result remains")
	}
	if f.writes != 1 {
		t.Fatal("wrote stale review")
	}
}
func TestReviewRenderFixedLabels(t *testing.T) {
	got := RenderReviewResult(testHead, "REVIEW-RESULT "+testHead+" WITHHELD tests,device,tests")
	if !strings.Contains(got, "実機検証、必要なテスト") {
		t.Fatal(got)
	}
	if RenderReviewResult(testHead, "REVIEW-RESULT "+testHead+" WITHHELD tests,untrusted") != "" {
		t.Fatal("accepted arbitrary label")
	}
}
