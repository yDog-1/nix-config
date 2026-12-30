package controller

import (
	"strings"
	"testing"
)

func TestPRStopMessageValidation(t *testing.T) {
	s := prStop{head: strings.Repeat("a", 40), phase: "pi", reason: "repair-limit", count: "3"}
	body, err := prMessage("repair", s, "active")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "/agent retry-repair <HEAD>") {
		t.Fatal("missing owner retry guidance")
	}
	s.head = "invalid"
	if _, err = prMessage("repair", s, "active"); err == nil {
		t.Fatal("accepted invalid head")
	}
}
func TestPRRevisionIgnoresUnrelatedFields(t *testing.T) {
	a, err := statusRevisionFor(`{"head":"abc","base":"main","baseOid":"def","headRef":"work","issue":42}`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := statusRevisionFor(`{"issue":42,"headRef":"work","baseOid":"def","base":"main","head":"abc","review":"changed"}`)
	if err != nil || a != b {
		t.Fatalf("revision mismatch: %v", err)
	}
}
