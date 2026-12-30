package controller

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/github"
)

func TestMergeReceiptHandoffBeyondInitialJournalLimit(t *testing.T) {
	for _, status := range []string{"proposed", "sent"} {
		t.Run(status, func(t *testing.T) {
			e, tx, gh := mergeReceiptFixture(t)
			legacy := largeMergeReceipt(status, 80<<10)
			if err := os.WriteFile(tx.Record+".merge", legacy, 0600); err != nil {
				t.Fatal(err)
			}
			_, code := e.planPR(context.Background(), 7, snap(), noReceiptRepair)
			wantCode, wantCalls := 1, 0
			if status == "proposed" {
				wantCode, wantCalls = 0, 1
			}
			if code != wantCode {
				t.Fatalf("%s legacy receipt: plan returned %d, want %d", status, code, wantCode)
			}
			for range 2 {
				if err := tx.TryMerge(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if gh.mergeCalls != wantCalls {
				t.Fatalf("merge calls = %d, want %d", gh.mergeCalls, wantCalls)
			}
			want := bytes.Replace(legacy, []byte(`"status":"proposed"`), []byte(`"status":"sent"`), 1)
			got, err := os.ReadFile(tx.Record + ".merge")
			if err != nil {
				t.Fatal(err)
			}
			if status == "sent" {
				if !bytes.Equal(got, legacy) {
					t.Fatal("inherited sent receipt was modified")
				}
			} else if a, b := mustReceiptObject(t, got), mustReceiptObject(t, want); !sameFields(a, b, "status", "extra", "head", "review") {
				t.Fatal("merge did not retain the receipt fields")
			}
		})
	}
}

func TestInvalidOrOversizedMergeReceiptsStayUntouched(t *testing.T) {
	for name, data := range map[string][]byte{
		"invalid JSON":   []byte(`{"status":"proposed"`),
		"unknown status": largeMergeReceipt("unknown", 0),
		"oversized":      largeMergeReceipt("proposed", 8<<20),
	} {
		t.Run(name, func(t *testing.T) {
			e, tx, gh := mergeReceiptFixture(t)
			path := tx.Record + ".merge"
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if _, code := e.planPR(context.Background(), 7, snap(), noReceiptRepair); code != 2 {
				t.Fatalf("invalid receipt selection returned %d", code)
			}
			if err := tx.TryMerge(context.Background()); err == nil || gh.mergeCalls != 0 {
				t.Fatalf("invalid receipt: err=%v, merge calls=%d", err, gh.mergeCalls)
			}
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("unreadable or modified receipt: %v", err)
			}
		})
	}
}

func TestMergeReceiptReaderAndWriterAgreeAtSizeLimit(t *testing.T) {
	_, tx, _ := mergeReceiptFixture(t)
	path := tx.Record + ".merge"
	padding := 8<<20 - len(largeMergeReceipt("sent", 0))
	atLimit := mustReceiptObject(t, largeMergeReceipt("sent", padding))
	if err := writeVerdict(path, atLimit, "sent"); err != nil {
		t.Fatal(err)
	}
	if _, err := readMergeReceipt(path); err != nil {
		t.Fatalf("reader rejected receipt written at the limit: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil || len(before) != 8<<20 {
		t.Fatalf("receipt is %d bytes: %v", len(before), err)
	}
	overLimit := mustReceiptObject(t, largeMergeReceipt("sent", padding+1))
	if err := writeVerdict(path, overLimit, "sent"); err == nil {
		t.Fatal("writer accepted a receipt beyond the reader limit")
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, before) {
		t.Fatalf("existing receipt was not preserved: %v", err)
	}
}

func noReceiptRepair(context.Context, string, github.Number, string, github.Number) (string, error) {
	return `{}`, nil
}

func mergeReceiptFixture(t *testing.T) (Engine, ReviewTransaction, *verdictFake) {
	t.Helper()
	e := Engine{State: t.TempDir(), Repo: "yDog-1/repo"}
	for _, name := range []string{"enabled", "merge-enabled"} {
		if err := os.WriteFile(filepath.Join(e.State, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	job := filepath.Join(e.State, "jobs", e.Repo, "pr-7")
	if err := os.MkdirAll(job, 0700); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(job, eventDigest("review:review")+".event")
	gh := &verdictFake{enabled: true, snapshot: snap(), mergePath: record + ".merge"}
	return e, ReviewTransaction{IO: gh, Repo: e.Repo, Number: 7, Job: job, Record: record}, gh
}

func largeMergeReceipt(status string, padding int) []byte {
	return []byte(strings.TrimSuffix(snap(), "}") + `,"status":"` + status + `","extra":"` + strings.Repeat("x", padding) + "\"}\n")
}

func mustReceiptObject(t *testing.T, data []byte) object {
	t.Helper()
	v, err := parseObject(data)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
