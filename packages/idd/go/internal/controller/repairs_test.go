package controller

import (
	"encoding/json"
	"testing"
	"time"
)

func TestRepairJSONEqual(t *testing.T) {
	tests := []struct {
		a, b  string
		equal bool
	}{
		{``, `null`, true},
		{`{"id":1,"notice":[2,"x"]}`, `{"notice":[2,"x"],"id":1}`, true},
		{`{"id":9007199254740992}`, `{"id":9007199254740993}`, false},
		{`{}`, `{} garbage`, false},
	}
	for _, tc := range tests {
		if got := repairJSONEqual(json.RawMessage(tc.a), json.RawMessage(tc.b)); got != tc.equal {
			t.Errorf("%s vs %s: %v", tc.a, tc.b, got)
		}
	}
}

func TestRemainingRepairTime(t *testing.T) {
	now := time.Now().Unix()
	if _, err := RemainingRepairTime(RepairReservation{Timeout: 30, At: now}); err != nil {
		t.Fatal(err)
	}
	for _, r := range []RepairReservation{{Timeout: 30, At: now + 60}, {Timeout: 1, At: now - 2}, {Timeout: 0, At: now}} {
		if _, err := RemainingRepairTime(r); err == nil {
			t.Errorf("accepted %+v", r)
		}
	}
}
