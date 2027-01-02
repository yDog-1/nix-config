package controller

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPiVerdictPreservesCarriageReturn(t *testing.T) {
	log := filepath.Join(t.TempDir(), "last.log")
	if err := os.WriteFile(log, []byte("previous\nMERGE head\r\n\n"), 0600); err != nil {
		t.Fatal(err)
	}
	last, previous, _, _, err := reviewPiLines(log, "head")
	if err != nil || last != "MERGE head\r" || previous != "previous" {
		t.Fatalf("last=%q previous=%q error=%v", last, previous, err)
	}
}

func TestSnapshotFingerprintRetainsJQSerialization(t *testing.T) {
	ref := "topic\u2028branch"
	got, err := snapshotTuple(`{"headRef":"`+ref+`","head":"abcdef"}`, "head", "headRef")
	if err != nil || got != `["abcdef","`+ref+`"]` {
		t.Fatalf("unexpected fingerprint input %q, %v", got, err)
	}
}
