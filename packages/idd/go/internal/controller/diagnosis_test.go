package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"idd/internal/github"
	"idd/internal/journal"
	"idd/internal/statedir"
)

const diagnosisRoot = "/nix/store/00000000000000000000000000000000-private-fixture"
const diagnosisID = "AAAAAAAAAAAAAAAAAAAAAAAAAA"
const diagnosisBlockedEvent = "1 blocked no-associated-pr 0123456789abcdef0123456789abcdef - 0 - - ordinary\n"

func diagnosisFixture(t *testing.T) (Engine, DiagnosisTarget, string, func(string, string)) {
	t.Helper()
	target := DiagnosisTarget{"yDog-1/example", 119}
	e := Engine{State: t.TempDir(), Repo: target.Repo, Runtime: "/not-a-runtime", SubmitWorker: func(string, []string, func(string) error) error {
		t.Fatal("diagnosis dispatched a worker")
		return nil
	}, ConfirmExit: func() { t.Fatal("diagnosis confirmed exit") }}
	job := "jobs/" + target.Repo + "/issue-119/"
	put := func(path, value string) {
		t.Helper()
		path = filepath.Join(e.State, path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put("generation/current", "1 "+diagnosisRoot+"\n")
	put(job+journal.InitialName(), diagnosisBlockedEvent)
	// Any broad state scan would encounter an invalid claim, Issue or PR.
	put("generation/claim-unrelated", "secret-unrelated-claim")
	put("jobs/"+target.Repo+"/issue-120/"+journal.InitialName(), "secret-unrelated-issue")
	put("jobs/"+target.Repo+"/pr-55/.event.merge", "secret-unrelated-pr")
	return e, target, job, put
}

func diagnosisTree(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		m[path] = info.Mode().String() + info.ModTime().String()
		if d.Type().IsRegular() {
			data, err := os.ReadFile(path)
			m[path] += string(data)
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return m
}

func diagnosisStable(t *testing.T, e Engine, target DiagnosisTarget, ev DiagnosisEvidence) Diagnosis {
	t.Helper()
	before := diagnosisTree(t, e.State)
	calls := 0
	got := e.Diagnose(t.Context(), target, diagnosisRoot, func(_ context.Context, requested DiagnosisTarget) (DiagnosisEvidence, error) {
		calls++
		if requested != target {
			t.Fatalf("read outside exact target: %+v", requested)
		}
		return ev, nil
	})
	if calls != 2 || !reflect.DeepEqual(before, diagnosisTree(t, e.State)) {
		t.Fatalf("diagnosis calls=%d or changed state", calls)
	}
	return got
}

func TestDiagnosisAttemptFacts(t *testing.T) {
	for _, tc := range []struct {
		process workerProcess
		want    DiagnosisValue
	}{
		{processZero, "exited-zero"}, {processNonzero, "exited-nonzero"}, {processUnknown, DiagnosisUnknown},
	} {
		t.Run(string(tc.process), func(t *testing.T) {
			e, target, job, put := diagnosisFixture(t)
			put(job+initialDiagnosticCurrent, diagnosisID+"\n")
			put(job+"initial-diagnostic-"+diagnosisID+".json", `{"attempt":1,"retry":"ordinary","observed_stage":"pi-exec","verified_checkpoint":"worktree-prepared","process":"`+string(tc.process)+`","pr_at_exit":"not-found","unused":"secret-worker-data"}`)
			r := diagnosisStable(t, e, target, DiagnosisEvidence{Target: target, Revision: "secret-revision", ManagedPR: DiagnosisNotFound, Controller: DiagnosisAvailable})
			if r.Version != 1 || r.ProcessExit != tc.want || r.Checkpoint != "worktree-prepared" || r.ManagedPRAtExit != DiagnosisNotFound || r.ManagedPR != DiagnosisNotFound || r.Reservation != DiagnosisBlocked || r.Blocker != journal.NoAssociatedPR || r.NormalCompletion != DiagnosisUnknown || r.OperatorSwitch != DiagnosisDisabled || r.Controller != DiagnosisAvailable || r.Schema != DiagnosisCompatible || r.Generation != DiagnosisCompatible {
				t.Fatalf("diagnosis: %+v", r)
			}
			b, err := json.Marshal(r)
			if err != nil || strings.Contains(string(b), "secret") || strings.Contains(string(b), "/nix/store") || strings.Contains(string(b), "0123456789abcdef") {
				t.Fatalf("unredacted diagnosis: %s (%v)", b, err)
			}
		})
	}
}

func TestDiagnosisDoesNotAttributeStaleExplicitRetryReceipt(t *testing.T) {
	e, target, job, put := diagnosisFixture(t)
	// Two explicit retry generations can both reach attempt 1. Model the
	// first generation's retained pointer when the second has committed its
	// journal but has not published its own attempt receipt.
	event := job + journal.InitialName()
	put(event, "1 blocked no-associated-pr 0123456789abcdef0123456789abcdef - 100 - [] explicit\n")
	put(job+initialDiagnosticCurrent, diagnosisID+"\n")
	put(job+"initial-diagnostic-"+diagnosisID+".json", `{"attempt":1,"retry":"explicit","observed_stage":"pi-exec","verified_checkpoint":"worktree-prepared","process":"exited-zero","pr_at_exit":"not-found"}`)
	put(event, "1 started - - - 200 - [] explicit\n")

	r := diagnosisStable(t, e, target, DiagnosisEvidence{Target: target, Revision: "fresh", ManagedPR: DiagnosisNotFound})
	if r.ProcessExit != DiagnosisUnknown || r.Checkpoint != DiagnosisUnknown || r.ManagedPRAtExit != DiagnosisUnknown ||
		r.ManagedPR != DiagnosisNotFound || !slices.Contains(r.Reasons, diagnosisMissingAttempt) {
		t.Fatalf("diagnosis attributed a stale retry receipt: %+v", r)
	}
}

func diagnosisProof(target DiagnosisTarget) *github.NormalCompletionEvidence {
	return &github.NormalCompletionEvidence{
		IssueID: "secret-issue", PRID: "secret-PR", PR: 23, MergeOID: "secret-merge", RelatedPRs: []github.Number{23},
		RelatedPRIdentities: []github.IssueIdentity{{ID: "secret-PR", Number: 23}},
		Revision:            github.NormalCompletionRevision{Repository: target.Repo, Issue: target.Issue, RepositoryID: "secret-repo", ClosureEventID: "secret-closure", MergedAt: time.Unix(10, 0)},
	}
}

func TestDiagnosisRemoteCompletionIsNotSettlement(t *testing.T) {
	for _, tc := range []struct {
		name, receipt               string
		worker, records, workerWant DiagnosisValue
	}{
		{"pending initial", "initial-start", DiagnosisLive, DiagnosisPending, DiagnosisLive},
		{"pending repair", "repair-start", DiagnosisUncertain, DiagnosisPending, DiagnosisUncertain},
		{"pending merge", "test.event.merge", DiagnosisUnknown, DiagnosisPending, DiagnosisUncertain},
		{"local inventory unknown", "", DiagnosisUnknown, DiagnosisUnknown, DiagnosisUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, target, job, put := diagnosisFixture(t)
			if tc.receipt == "initial-start" {
				put(job+tc.receipt, "private")
			} else if tc.receipt != "" {
				put("jobs/"+target.Repo+"/pr-23/"+tc.receipt, "private")
			}
			r := diagnosisStable(t, e, target, DiagnosisEvidence{Target: target, Revision: "verified-revision", Normal: diagnosisProof(target), Worker: tc.worker, Controller: DiagnosisUnavailable})
			if r.NormalCompletion != DiagnosisConfirmed || r.ExecutionRecords != tc.records || r.Worker != tc.workerWant || r.Reservation != DiagnosisBlocked || r.Controller != DiagnosisUnavailable || !slices.Contains(r.Reasons, diagnosisControllerDown) {
				t.Fatalf("diagnosis: %+v", r)
			}
		})
	}
}

func TestDiagnosisDoesNotReadMissingHistoricalPR(t *testing.T) {
	e, target, job, put := diagnosisFixture(t)
	put(job+journal.InitialName(), "1 started exited - - 0 - [\"42@2026-12-31T03:13:43Z\"] ordinary\n")
	prs := "jobs/" + target.Repo + "/"
	if err := os.MkdirAll(filepath.Join(e.State, prs, "pr-23"), 0700); err != nil {
		t.Fatal(err)
	}
	put(prs+"pr-42/repair-start", "outstanding")
	// If the observer opens this unverified directory, it will either report
	// the handoff or fail when checking the nonregular entry.
	if err := os.Mkdir(filepath.Join(e.State, prs, "pr-42", "invalid.event.merge"), 0700); err != nil {
		t.Fatal(err)
	}
	r := diagnosisStable(t, e, target, DiagnosisEvidence{Target: target, Revision: "verified-revision", Normal: diagnosisProof(target)})
	if r.Observation != DiagnosisConfirmed || r.NormalCompletion != DiagnosisConfirmed || r.ExecutionRecords != DiagnosisUnknown ||
		!slices.Contains(r.Reasons, diagnosisLocalUnknown) {
		t.Fatalf("diagnosis trusted an incomplete PR inventory: %+v", r)
	}
}

func TestDiagnosisDefersDirectoryChangeAtEnumeration(t *testing.T) {
	for _, journalName := range []string{"unclassified.event", "repair-journal"} {
		t.Run(journalName, func(t *testing.T) {
			path := t.TempDir()
			entry := filepath.Join(path, journalName)
			if err := os.WriteFile(entry, []byte("unclassified"), 0600); err != nil {
				t.Fatal(err)
			}
			// Make the pre-mutation mtime distinct even on a coarse filesystem.
			old := time.Unix(10, 0)
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
			d, err := statedir.Observe(path)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			l := diagnosisLocal{stamps: map[string]diagnosisEntry{}, inventory: true}
			l.trackDir("job", d, true)
			// Remove the journal after the pre-enumeration stamp, exactly
			// when the resulting inventory could incorrectly look complete.
			if err := os.Remove(entry); err != nil {
				t.Fatal(err)
			}
			if names, err := d.Names(4096); err != nil || len(names) != 0 {
				t.Fatalf("expected empty inventory after removal: %v, %v", names, err)
			}
			before := l
			(diagnosisDir{&l, d, "job"}).verifyInventory()
			r := finishDiagnosis(unknownDiagnosis(119), before, l, DiagnosisEvidence{})
			if r.Observation != DiagnosisDeferred || !slices.Equal(r.Reasons, []DiagnosisReason{diagnosisChanged}) || r.ExecutionRecords != DiagnosisUnknown {
				t.Fatalf("diagnosis accepted a changed directory: %+v", r)
			}
		})
	}
}

func TestDiagnosisDefersInventoryClassificationChange(t *testing.T) {
	before := diagnosisLocal{inventory: false}
	after := before
	after.inventory = true
	r := finishDiagnosis(unknownDiagnosis(119), before, after, DiagnosisEvidence{})
	if r.Observation != DiagnosisDeferred || !slices.Equal(r.Reasons, []DiagnosisReason{diagnosisChanged}) {
		t.Fatalf("diagnosis accepted a changed inventory classification: %+v", r)
	}
}

func TestDiagnosisUnsupportedAndMissingState(t *testing.T) {
	for _, name := range []string{"legacy", "missing manifest", "unsupported schema", "missing event", "unsupported event", "different generation", "missing state"} {
		t.Run(name, func(t *testing.T) {
			e, target, job, put := diagnosisFixture(t)
			remove := func(path string) {
				if err := os.RemoveAll(filepath.Join(e.State, path)); err != nil {
					t.Fatal(err)
				}
			}
			want, reason := DiagnosisCompatible, diagnosisMissingEvent
			switch name {
			case "legacy":
				remove("generation")
				want, reason = DiagnosisLegacy, diagnosisLegacy
			case "missing manifest":
				remove("generation/current")
				want, reason = DiagnosisMissing, diagnosisSchemaMissing
			case "unsupported schema":
				put("generation/current", "2 "+diagnosisRoot+"\n")
				want, reason = DiagnosisUnsupported, diagnosisSchemaInvalid
			case "missing event":
				remove(job + journal.InitialName())
				put(job+initialDiagnosticCurrent, diagnosisID+"\n")
			case "unsupported event":
				put(job+journal.InitialName(), "1 future-format\n")
				reason = diagnosisInvalidEvent
			case "different generation":
				put("generation/current", "1 "+diagnosisRoot+"-other\n")
				reason = diagnosisOtherGeneration
			case "missing state":
				e.State = filepath.Join(e.State, "absent")
				r := e.Diagnose(t.Context(), target, diagnosisRoot, nil)
				if r.Schema != DiagnosisMissing || r.OperatorSwitch != DiagnosisUnknown {
					t.Fatalf("diagnosis: %+v", r)
				}
				if _, err := os.Lstat(e.State); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("created missing state: %v", err)
				}
				return
			}
			r := diagnosisStable(t, e, target, DiagnosisEvidence{Target: target})
			if r.Schema != want || !slices.Contains(r.Reasons, reason) || r.ProcessExit != DiagnosisUnknown || r.Checkpoint != DiagnosisUnknown || r.ExecutionRecords != DiagnosisUnknown {
				t.Fatalf("diagnosis: %+v", r)
			}
		})
	}
}

func TestDiagnosisDefersUnverifiableSamples(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason DiagnosisReason
	}{
		{"local changed", diagnosisChanged}, {"remote changed", diagnosisChanged}, {"wrong target", diagnosisConflict},
		{"conflicting receipts", diagnosisConflict}, {"source unavailable", diagnosisObservationLost}, {"linked state", diagnosisObservationLost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, target, job, put := diagnosisFixture(t)
			if tc.name == "conflicting receipts" {
				put(job+journal.NormalCompletionName, "secret")
				put(job+"initial-abandoned", "secret")
			}
			if tc.name == "linked state" {
				if err := os.Symlink(filepath.Join(e.State, "generation/current"), filepath.Join(e.State, job, "initial-start")); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			r := e.Diagnose(t.Context(), target, diagnosisRoot, func(context.Context, DiagnosisTarget) (DiagnosisEvidence, error) {
				calls++
				ev := DiagnosisEvidence{Target: target, Revision: "first", ManagedPR: DiagnosisNotFound}
				if calls == 2 {
					switch tc.name {
					case "local changed":
						// Replace an entry with identical bytes. Inode change still counts.
						put(job+"new", diagnosisBlockedEvent)
						if err := os.Rename(filepath.Join(e.State, job, "new"), filepath.Join(e.State, job, journal.InitialName())); err != nil {
							t.Fatal(err)
						}
					case "remote changed":
						ev.Revision = "second"
					case "wrong target":
						ev.Target.Issue++
					case "source unavailable":
						return ev, errors.New("secret-source-error")
					}
				}
				return ev, nil
			})
			if r.Observation != DiagnosisDeferred || !slices.Equal(r.Reasons, []DiagnosisReason{tc.reason}) || r.ManagedPR != DiagnosisUnknown || r.Reservation != DiagnosisUnknown {
				t.Fatalf("diagnosis: %+v", r)
			}
		})
	}
}
