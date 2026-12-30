package journal

import (
	"errors"
	"reflect"
	"testing"
)

func TestDecodeInitial(t *testing.T) {
	const nonce = "11111111111111111111111111111111"
	for _, tc := range []struct {
		name string
		raw  string
		want Initial
	}{
		{"old terminal reservation", "1 done\n", Initial{Attempts: 1, State: Done, Cursor: "0", Retry: Ordinary}},
		{"old uncertain start", "1 started\n", Initial{Attempts: 1, State: Started, Cursor: "0", Retry: Ordinary}},
		{"old stop", "1 blocked no-associated-pr " + nonce + " - 0\n", Initial{
			Attempts: 1, State: Blocked, Reason: NoAssociatedPR, Nonce: nonce, Cursor: "0", Retry: Ordinary,
		}},
		{"new uncertain start", "2 started - - - 0 50 [] ordinary\n", Initial{
			Attempts: 2, State: Started, Parent: "50", Cursor: "0", ClosedPRs: []string{}, Retry: Ordinary,
		}},
		{"confirmed failure", "2 started exited - - 0 50 [] ordinary\n", Initial{
			Attempts: 2, State: Started, Exited: true, Parent: "50", Cursor: "0", ClosedPRs: []string{}, Retry: Ordinary,
		}},
		{"in-flight notice", "2 blocked worker-interrupted " + nonce + " sent 3000 50 [] ordinary\n", Initial{
			Attempts: 2, State: Blocked, Reason: WorkerInterrupted, Nonce: nonce, NoticeSent: true,
			Cursor: "3000", Parent: "50", ClosedPRs: []string{}, Retry: Ordinary,
		}},
		{"confirmed notice", "2 blocked pr-closed " + nonce + " 9007199254740993 123 50 [] ordinary\n", Initial{
			Attempts: 2, State: Blocked, Reason: PRClosed, Nonce: nonce, NoticeID: "9007199254740993",
			Cursor: "123", Parent: "50", ClosedPRs: []string{}, Retry: Ordinary,
		}},
		{"explicit retry", "0 started - - - 1000 - [\"37@2026-04-01T00:00:00Z\"] explicit\n", Initial{
			State: Started, Cursor: "1000", ClosedPRs: []string{"37@2026-04-01T00:00:00Z"}, Retry: Explicit,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeInitial(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			if got.Raw != tc.raw || !reflect.DeepEqual(got.Initial, tc.want) {
				t.Fatalf("got %+v, want %+v and exact input bytes", got, tc.want)
			}
		})
	}
}

func TestRejectUnsupportedInitial(t *testing.T) {
	for _, raw := range []string{
		"", "1", "1 done", "1 done\n1 started\n", "1 future-format nonsense\n", "4 done\n", "-1 started\n",
		"1 do\x00ne\n", "1 blocked unknown\n", "1 blocked no-associated-pr invalid-nonce\n",
		"0 started future-phase\n", "0 started - - - invalid-cursor\n", "0 started - - - 0 bad-parent\n",
		"0 started - - - 0 - - explicit\n", "0 started - - - 0 - {\"new\":true} ordinary\n",
		"0 started - - - 0 - [] ordinary extra\n", "0 started - - - 0 - [\"12@never\"] explicit\n",
	} {
		if _, err := DecodeInitial(raw); !errors.Is(err, ErrUnsupported) {
			t.Errorf("DecodeInitial(%q): got %v, want ErrUnsupported", raw, err)
		}
	}
}
