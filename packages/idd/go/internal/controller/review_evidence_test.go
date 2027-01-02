package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/github"
	"idd/internal/investigator"
	"idd/internal/verification"
)

func TestReviewHoldPublishesOnlyRevisionBoundCatalogData(t *testing.T) {
	tx, fake := setup(t)
	tx.Repo = "yDog-1/fixture"
	var snapshot prIntakeSnapshot
	raw := strings.Replace(snap(), `"trusted":true`, `"number":42,"linkedIssue":7,"trusted":true`, 1)
	raw = strings.Replace(raw, `"baseOid":"base"`, `"baseOid":"`+strings.Repeat("b", 40)+`"`, 1)
	fake.snapshot = raw
	if err := json.Unmarshal([]byte(raw), &snapshot); err != nil {
		t.Fatal(err)
	}
	event := eventDigest("review:" + *snapshot.Review)
	if err := atomicFile(filepath.Join(tx.Job, event+".event"), []byte("2 done result "+testHead+"\n")); err != nil {
		t.Fatal(err)
	}
	const secret = "ghp_secret-fixture-value"
	for _, tc := range []struct{ gap, detail, want string }{
		{"end-to-end", "verification-cli-delivery missing", "Issue and PR delivery, readback and durable receipt"},
		{"tests", "synthetic-refusal-control incomplete", "refusal-control returns known-refusal"},
		{"tests", "synthetic-refusal-control " + secret, "expected check identity: unavailable"},
		{"tests", "synthetic-refusal-control missing " + secret, "expected check identity: unavailable"},
		{"tests", "", "expected check identity: unavailable"},
	} {
		line := "REVIEW-RESULT " + testHead + " WITHHELD " + tc.gap
		h := newReviewHold(tx.Repo, snapshot, event, 2, line, "REVIEW-EVIDENCE "+testHead+" "+tc.detail, false, "check-policy")
		if err := tx.stageReviewResult(json.RawMessage(raw), event, 2, testHead, line, &h); err != nil {
			t.Fatal(err)
		}
		if h.Status != evidenceManual {
			t.Fatalf("unexpected execution authority: %+v", h)
		}
		data, _ := os.ReadFile(tx.ResultFile)
		if err := tx.publishReviewResult(context.Background(), data); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(fake.lastBody, tc.want) || !strings.Contains(fake.lastBody, event) || strings.Contains(fake.lastBody, secret) || strings.Contains(string(data), secret) {
			t.Fatalf("unsafe or unactionable result: %s", fake.lastBody)
		}
	}
	fake.snapshot = strings.Replace(raw, testHead, strings.Repeat("e", 40), 1)
	writes := fake.writes
	if err := tx.DeliverReviewResult(context.Background()); err != nil || fake.writes != writes {
		t.Fatal("old HEAD result was delivered", err)
	}
	stale := newReviewHold(tx.Repo, snapshot, testEvent, 2, "REVIEW-RESULT "+testHead+" WITHHELD tests",
		"REVIEW-EVIDENCE "+strings.Repeat("e", 40)+" synthetic-refusal-control missing", false, "")
	if stale.Criterion != "" || stale.Status != evidenceManual {
		t.Fatal("accepted a stale diagnosis")
	}
}

func TestBoundReviewDeliveryRejectsSupersededResults(t *testing.T) {
	for _, evidence := range []bool{false, true} {
		for _, change := range []string{"same origin", "origin changed", "attempt changed", "origin temporarily unavailable"} {
			t.Run(fmt.Sprintf("evidence=%t/%s", evidence, change), func(t *testing.T) {
				tx, fake := setup(t)
				tx.Repo = "yDog-1/fixture"
				raw := strings.Replace(snap(), `"trusted":true`, `"number":42,"linkedIssue":7,"trusted":true`, 1)
				raw = strings.Replace(raw, `"baseOid":"base"`, `"baseOid":"`+strings.Repeat("b", 40)+`"`, 1)
				fake.snapshot = raw
				var snapshot prIntakeSnapshot
				if err := json.Unmarshal([]byte(raw), &snapshot); err != nil {
					t.Fatal(err)
				}
				event := eventDigest("review:" + *snapshot.Review)
				if evidence {
					event = evidenceReviewEvent(testHead)
				}
				line := "REVIEW-RESULT " + testHead + " WITHHELD tests"
				h := newReviewHold(tx.Repo, snapshot, event, 1, line, "", evidence, "")
				path := filepath.Join(tx.Job, event+".event")
				if err := tx.stageReviewResult(json.RawMessage(raw), event, 1, testHead, line, &h); err != nil {
					t.Fatal(err)
				}
				journal := "1 started result " + testHead + "\n"
				start := filepath.Join(tx.Job, "review-start")
				if change == "attempt changed" {
					journal = "2 started result " + testHead + "\n"
					if err := atomicFile(start, []byte(event+" 2 "+testEvent+"\n")); err != nil {
						t.Fatal(err)
					}
				}
				if err := atomicFile(path, []byte(journal)); err != nil {
					t.Fatal(err)
				}
				saved, err := os.ReadFile(tx.ResultFile)
				if err != nil {
					t.Fatal(err)
				}
				if err := tx.FinishSavedReview(saved, 3); err != nil {
					t.Fatal(err)
				}
				if change == "attempt changed" {
					if b, err := os.ReadFile(path); err != nil || string(b) != journal {
						t.Fatal("recovery overwrote a different attempt", err)
					}
				}
				if change == "origin changed" {
					fake.snapshot = strings.Replace(raw, `"review":"review"`, `"review":"new-owner-review-trigger"`, 1)
				}
				if change == "origin temporarily unavailable" {
					if err := atomicFile(start, []byte(event+" 1 "+testEvent+"\n")); err != nil {
						t.Fatal(err)
					}
					fake.snapshot = strings.Replace(raw, `"review":"review"`, `"review":null`, 1)
					if err := tx.DeliverReviewResult(context.Background()); err != nil || fake.writes != 0 {
						t.Fatal("published while the review signal was unavailable", err)
					}
					for _, path := range []string{tx.ResultFile, start} {
						if _, err := os.Stat(path); err != nil {
							t.Fatal("discarded current review state while gated", err)
						}
					}
					fake.snapshot = raw
				}
				if err := tx.DeliverReviewResult(context.Background()); err != nil {
					t.Fatal(err)
				}
				shouldDeliver := change == "same origin" || change == "origin temporarily unavailable"
				if shouldDeliver && fake.writes != 1 || !shouldDeliver && fake.writes != 0 {
					t.Fatalf("unexpected deliveries: %d", fake.writes)
				}
				if _, err := os.Stat(tx.ResultFile); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("pending result was not settled", err)
				}
				if change == "attempt changed" {
					if _, err := os.Stat(start); err != nil {
						t.Fatal("discarding an old result removed the newer start receipt", err)
					}
				}
			})
		}
	}
}

func TestConfirmedEvidenceSchedulesOneIndependentReview(t *testing.T) {
	for _, scenario := range []string{"pass", "policy-recovered", "release-recovered", "incomplete", "wrong-attempt", "wrong-revision", "wrong-criterion", "wrong-target", "unsupported-policy", "terminal-hold", "unverified-request", "required-failed", "wrong-run-mode", "unmatched-pr", "supplemental-and-release", "duplicate-check", "interrupted"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			refusal := "explicit-refusal"
			if scenario == "incomplete" {
				refusal = "missing"
			}
			projection := verificationProjection(t, 0, false, refusal)
			state, api, cfg := verificationFixture(t, github.VerifyPR, projection)
			r := &cfg.Request
			signal := eventDigest("fixture-signal")
			r.ReviewEvent, r.ReviewAttempt, r.Criterion = eventDigest("review:"+signal), 2, "synthetic-refusal-control"
			api.current = *r
			e := Engine{State: state, Repo: r.Repo}
			job := filepath.Join(state, "jobs", r.Repo, "pr-"+r.Number.String())
			if err := os.MkdirAll(job, 0700); err != nil {
				t.Fatal(err)
			}
			policy := filepath.Join(state, "review-check-policy", r.Repo+".tsv")
			if err := os.MkdirAll(filepath.Dir(policy), 0700); err != nil {
				t.Fatal(err)
			}
			const rules = "required\tW_ci\tpull_request\tbuild\nsupplemental\tW_ci\tworkflow_dispatch\tbuild\nsupplemental\tW_rehearsal\tworkflow_dispatch\trehearsal\n"
			const releaseRule = "release\tW_release\tworkflow_dispatch\tvalidate\n"
			setPolicy := func(text string) {
				t.Helper()
				if err := os.WriteFile(policy, []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if scenario != "policy-recovered" {
				setPolicy(rules)
			}
			if scenario == "release-recovered" {
				setPolicy(rules + releaseRule)
			}
			const requiredRow = `{"workflow":"W_ci","mode":"pull_request","prMatched":true,"job":"build","outcome":"success"}`
			source := fmt.Sprintf(`{"number":%d,"trusted":true,"state":"OPEN","draft":false,"head":%q,"headRef":"topic","base":"main","baseOid":%q,"review":%q,"repair":null,"reviewChecks":[%s]}`, r.Number, r.Revision, r.Base, signal, requiredRow)
			var s prIntakeSnapshot
			if err := json.Unmarshal([]byte(source), &s); err != nil {
				t.Fatalf("fixture invalid: %+v %v", s, err)
			}
			hold := newReviewHold(e.Repo, s, r.ReviewEvent, r.ReviewAttempt, "REVIEW-RESULT "+r.Revision+" WITHHELD tests",
				"REVIEW-EVIDENCE "+r.Revision+" "+r.Criterion+" missing", scenario == "terminal-hold", reviewCheckPolicy(state, r.Repo, s))
			record := filepath.Join(job, r.ReviewEvent+".event")
			if err := writeEvidenceState(record+".hold", hold); err != nil {
				t.Fatal(err)
			}
			if err := atomicFile(record, []byte("2 done result "+r.Revision+"\n")); err != nil {
				t.Fatal(err)
			}
			cfg.ReviewSnapshot = func(context.Context, github.Number) (string, error) { return source, nil }
			plan := func() (PRPlan, int) { return e.planPR(ctx, s.Number, source, nil) }
			if _, code := plan(); code != 1 {
				t.Fatal("review was scheduled without a confirmed receipt", code)
			}
			switch scenario {
			case "wrong-attempt":
				r.ReviewAttempt = 1
			case "wrong-revision":
				r.Revision = strings.Repeat("e", 40)
			case "wrong-criterion":
				r.Criterion = "synthetic-fixture-coverage"
			case "wrong-target":
				r.Number++
			case "unsupported-policy":
				if err := os.Remove(policy); err != nil {
					t.Fatal(err)
				}
			case "required-failed":
				source = strings.Replace(source, `"success"`, `"failure"`, 1)
			case "wrong-run-mode":
				// The same workflow and job were successful, but in a supplemental run.
				source = strings.Replace(source, `"pull_request","prMatched":true`, `"workflow_dispatch","prMatched":false`, 1)
				if json.Unmarshal([]byte(source), &s) != nil || reviewCheckPolicy(state, r.Repo, s) != "required-check" {
					t.Fatal("supplemental success was accepted as required PR evidence")
				}
			case "unmatched-pr":
				source = strings.Replace(source, `"prMatched":true`, `"prMatched":false`, 1)
			case "supplemental-and-release":
				setPolicy(rules + releaseRule)
				source = strings.Replace(source, requiredRow, requiredRow+`,{"workflow":"W_rehearsal","mode":"workflow_dispatch","job":"rehearsal","outcome":"failure"}`, 1)
				if json.Unmarshal([]byte(source), &s) != nil || reviewCheckPolicy(state, r.Repo, s) != "release-check" {
					t.Fatal("rehearsal substituted for separate release validation")
				}
			case "duplicate-check":
				source = strings.Replace(source, requiredRow, requiredRow+","+requiredRow, 1)
			case "interrupted":
				api.post = func(string) error { return fakeReportFailure }
			}
			api.current = *r
			if scenario == "unverified-request" {
				api.current.RequestID = "IC_different"
			}
			runs := 0
			run := func(ctx context.Context, pin investigator.Approval, in string) (investigator.Result, error) {
				runs++
				return mockVerification(ctx, pin, in)
			}
			call := func() (VerificationResult, error) { return deliverVerification(ctx, api, cfg, state, projection, run) }
			if scenario == "policy-recovered" || scenario == "release-recovered" {
				if _, err := call(); err == nil || runs != 0 || api.posts != 0 || hold.Status != evidenceManual {
					t.Fatal("original policy blocker did not retain the hold", err)
				}
				if scenario == "policy-recovered" {
					setPolicy(rules)
				} else {
					source = strings.Replace(source, requiredRow, requiredRow+`,{"workflow":"W_release","mode":"workflow_dispatch","job":"validate","outcome":"success"}`, 1)
				}
				if _, code := plan(); code != 1 {
					t.Fatal("clearing the blocker alone scheduled a review", code)
				}
			}
			got, err := call()
			switch scenario {
			case "pass", "policy-recovered", "release-recovered":
				if saved, err := readEvidenceState[reviewHold](record + ".hold"); err != nil || saved != hold {
					t.Fatal("admission rewrote the original diagnosis", err)
				}
				if got.Outcome != verification.Passed || err != nil || runs != 1 {
					t.Fatalf("verification: %+v %v; runs=%d", got, err, runs)
				}
				p, code := plan()
				if code != 0 || !p.EvidenceReview || p.DeliveryOnly || p.Event == r.ReviewEvent || p.Attempts != 0 {
					t.Fatalf("not an independent review plan: %+v (%d)", p, code)
				}
				if _, err := call(); err != nil || runs != 1 || api.posts != 1 {
					t.Fatalf("duplicate receipt reran verification: %d runs %d posts %v", runs, api.posts, err)
				}
				original := source
				source = strings.Replace(source, `"success"`, `"failure"`, 1)
				if _, code := plan(); code != 1 {
					t.Fatal("receipt bypassed a newly failed required check", code)
				}
				source = original
				receipt, err := readEvidenceState[reviewEvidenceReceipt](record + ".receipt")
				if err != nil {
					t.Fatal(err)
				}
				stale := receipt
				stale.Hold.Attempt--
				if err := writeEvidenceState(record+".receipt", stale); err != nil {
					t.Fatal(err)
				}
				if _, code := plan(); code != 1 {
					t.Fatal("stale receipt scheduled review", code)
				}
				if err := writeEvidenceState(record+".receipt", receipt); err != nil {
					t.Fatal(err)
				}
				if err := atomicFile(p.Record, []byte("1 started pi "+r.Revision+"\n")); err != nil {
					t.Fatal(err)
				}
				if _, code := plan(); code != 1 {
					t.Fatal("interrupted re-review replayed", code)
				}
				if err := atomicFile(p.Record, []byte("1 started prepare "+r.Revision+"\n")); err != nil {
					t.Fatal(err)
				}
				if _, code := plan(); code != 1 {
					t.Fatal("unconfirmed launch retried", code)
				}
				if err := atomicFile(p.Record, []byte(fmt.Sprintf("%d started not-launched %s\n", evidenceAttemptLimit, r.Revision))); err != nil {
					t.Fatal(err)
				}
				rec := prReconciler{e: &e, ctx: ctx, number: r.Number, snapRaw: source, snap: prSnapshot{Head: r.Revision}, job: job}
				stop, err := rec.current("review", *s.Review, "")
				if err != nil || stop == nil || stop.reason != "attempt-limit" || stop.phase != "prepare" {
					t.Fatalf("missing evidence retry budget stop: %+v, %v", stop, err)
				}
			case "incomplete":
				if got.Outcome != verification.Incomplete || err != nil || runs != 1 {
					t.Fatalf("incomplete: %+v %v; runs=%d", got, err, runs)
				}
			case "interrupted":
				if !errors.Is(err, errReportReceipt) || got.Delivery != ReportUncertain || runs != 1 {
					t.Fatalf("interrupted: %+v %v; runs=%d", got, err, runs)
				}
			default:
				if err == nil || runs != 0 || api.posts != 0 {
					t.Fatalf("unadmitted verification: %+v %v; runs=%d posts=%d", got, err, runs, api.posts)
				}
			}
			if _, code := plan(); code != 1 {
				t.Fatal("unexpected further review", code)
			}
		})
	}
}

func TestReviewEvidenceNeverMergesOnReceiptOrWithheld(t *testing.T) {
	merge := "MERGE " + testHead
	withheld := "REVIEW-RESULT " + testHead + " WITHHELD tests"
	clear := "REVIEW-RESULT " + testHead + " NO-FINDINGS"
	if line, allowed := reviewSignals(testHead, merge, withheld, false); line != withheld || allowed {
		t.Fatal("WITHHELD became approval")
	}
	if line, allowed := reviewSignals(testHead, merge, clear, true); line != clear || allowed {
		t.Fatal("evidence review admitted automatic merge")
	}
}
