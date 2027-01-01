package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"idd/internal/github"
	"idd/internal/investigator"
)

const reportSnapshot = "idd-synthetic-report-fixture-v1\nprivate-canary /hidden/local/path $(do-not-run)"

var fakeReportFailure = errors.New("private-canary: fake transport/tool error")

type reportGitHub struct {
	executionFixture
	t        *testing.T
	comments []github.Comment
	readErr  error
	post     func(string) error
	posts    int
}

func (f *reportGitHub) Comments(_ context.Context, n github.Number) ([]github.Comment, error) {
	if n != executionIssue {
		f.t.Fatalf("read comments on wrong Issue #%s", n)
	}
	return f.comments, f.readErr
}

func (f *reportGitHub) PostStatus(_ context.Context, n github.Number, body string) error {
	if n != executionIssue || f.Repository() != executionRepo {
		f.t.Fatalf("post on wrong Issue #%s", n)
	}
	f.posts++
	return f.post(body)
}

func (f *reportGitHub) record(body string) error {
	for _, unwanted := range []string{"private-canary", "/hidden/", "do-not-run", `"version"`} {
		if strings.Contains(body, unwanted) {
			f.t.Fatalf("unsafe report contains %q", unwanted)
		}
	}
	c := github.Comment{ID: int64(100 + len(f.comments)), Body: body}
	c.User = &struct {
		Type  string `json:"type"`
		Login string `json:"login"`
	}{"User", "yDog-1"}
	f.comments = append(f.comments, c)
	return nil
}

func reportFixture(t *testing.T) (string, *reportGitHub, InvestigationReportConfig) {
	t.Helper()
	state, execution := syntheticExecutionFixture(t)
	api := &reportGitHub{executionFixture: execution, t: t}
	api.post = api.record
	cfg := InvestigationReportConfig{Enabled: true, InvestigationExecution: InvestigationExecution{
		Allowlist: []string{executionRepo}, Backend: investigator.Backend{Model: investigator.SyntheticReportModel},
		Approval: investigator.Approval{Repo: executionRepo, Issue: executionIssue, Revision: strings.Repeat("a", 40), Digest: sha256.Sum256([]byte(reportSnapshot))},
	}}
	return state, api, cfg
}

func mockedReport(_ context.Context, pin investigator.Approval, snapshot string) (investigator.Result, error) {
	return investigator.Result{Input: pin, Text: investigator.SyntheticReport(snapshot)}, nil
}

func TestInvestigationReportReconcilesReceipt(t *testing.T) {
	for _, kind := range []string{"read failed after POST", "response lost", "cancelled during POST", "successful response without receipt", "POST failed without receipt"} {
		t.Run(kind, func(t *testing.T) {
			state, api, cfg := reportFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var firstBody string
			api.post = func(body string) error {
				firstBody = body
				switch kind {
				case "read failed after POST":
					api.readErr = fakeReportFailure
				case "cancelled during POST":
					cancel()
				case "successful response without receipt":
					return nil
				case "POST failed without receipt":
					return fakeReportFailure
				}
				_ = api.record(body)
				return fakeReportFailure
			}
			calls := 0
			run := func(ctx context.Context, pin investigator.Approval, snapshot string) (investigator.Result, error) {
				calls++
				return mockedReport(ctx, pin, snapshot)
			}
			want := ReportUncertain
			if kind == "response lost" {
				want = ReportDelivered // the exact read confirms it in the same call
			}
			if got, err := deliverInvestigationReport(ctx, api, cfg, state, executionIssue, reportSnapshot, run); got != want || (err == nil) != (want == ReportDelivered) {
				t.Fatalf("first call = %q, %v; want %q", got, err, want)
			}
			api.readErr = nil
			want = ReportUncertain
			if len(api.comments) == 1 {
				want = ReportDelivered
			}
			if got, err := deliverInvestigationReport(context.Background(), api, cfg, state, executionIssue, reportSnapshot, run); got != want || (err == nil) != (want == ReportDelivered) {
				t.Fatalf("restart = %q, %v; want %q", got, err, want)
			}
			if api.posts != 1 || calls != 1 {
				t.Fatalf("duplicate publication or model run: POSTs=%d runs=%d", api.posts, calls)
			}
			if want == ReportUncertain {
				api.post = func(body string) error {
					if body == firstBody {
						t.Fatal("retry reused the first intent's receipt")
					}
					return api.record(body)
				}
				cfg.ConfirmAbsentAttempt = 2 // wrong receipt must not authorize a retry
				if got, _ := deliverInvestigationReport(context.Background(), api, cfg, state, executionIssue, reportSnapshot, run); got != ReportUncertain || api.posts != 1 {
					t.Fatal("stale attestation was accepted")
				}
				cfg.ConfirmAbsentAttempt = 1 // fixture knows it did not write
				if got, err := deliverInvestigationReport(context.Background(), api, cfg, state, executionIssue, reportSnapshot, run); got != ReportDelivered || err != nil || api.posts != 2 || len(api.comments) != 1 || calls != 1 {
					t.Fatalf("verified recovery = %q, %v; POSTs=%d runs=%d", got, err, api.posts, calls)
				}
			}
		})
	}
}

func TestInvestigationReportRejectsPreexistingReport(t *testing.T) {
	for _, receipt := range []string{"", strings.Repeat("a", 32)} {
		state, api, cfg := reportFixture(t)
		body := renderInvestigationReport(cfg.Approval, investigator.ProjectionReport(reportSnapshot))
		_ = api.record(body + reportMarker(receipt))
		got, err := deliverInvestigationReport(context.Background(), api, cfg, state, executionIssue, reportSnapshot, mockedReport)
		if got != ReportNotDelivered || !errors.Is(err, errReportReceipt) || api.posts != 0 || len(api.comments) != 1 {
			t.Fatalf("preexisting report settled or replaced: %q %v, POSTs=%d", got, err, api.posts)
		}
		lock, file, err := lockReportJournal(state, executionRepo, executionIssue)
		if err != nil {
			t.Fatal(err)
		}
		j, err := readReportJournal(lock, file, cfg.Approval)
		_ = lock.Close()
		if err != nil || j.PostAttempts != 0 || j.CommentID != 0 || j.Receipt != "" {
			t.Fatal("preexisting report changed the delivery journal")
		}
	}
}

func TestInvestigationReportDoesNotAdoptConflictingReceipt(t *testing.T) {
	for _, kind := range []string{"wrong author", "changed body", "duplicate", "wrong issue identity", "legacy marker", "wrong receipt"} {
		t.Run(kind, func(t *testing.T) {
			state, api, cfg := reportFixture(t)
			var body string
			api.post = func(sent string) error {
				body = sent
				return fakeReportFailure
			}
			ctx := context.Background()
			if got, _ := deliverInvestigationReport(ctx, api, cfg, state, executionIssue, reportSnapshot, mockedReport); got != ReportUncertain {
				t.Fatalf("fixture did not leave an unresolved receipt: %q", got)
			}
			_ = api.record(body)
			plain := renderInvestigationReport(cfg.Approval, investigator.ProjectionReport(reportSnapshot))
			switch kind {
			case "wrong author":
				api.comments[0].User.Login = "other-user"
			case "changed body":
				api.comments[0].Body = "changed\n" + body
				cfg.ConfirmAbsentAttempt = 1 // conflict blocks even explicit recovery
			case "duplicate":
				_ = api.record(body)
			case "legacy marker":
				api.comments[0].Body = plain + reportMarker("")
			case "wrong receipt":
				// Same content but a different marker from the outstanding intent.
				wrong := plain + reportMarker(strings.Repeat("a", 32))
				if wrong == body {
					wrong = plain + reportMarker(strings.Repeat("b", 32))
				}
				api.comments[0].Body = wrong
			case "wrong issue identity":
				api.alter = func(issue *github.Issue) { issue.ID = "different-issue" }
			}
			got, err := deliverInvestigationReport(ctx, api, cfg, state, executionIssue, reportSnapshot, nil)
			if got != ReportUncertain || !errors.Is(err, errReportReceipt) || api.posts != 1 {
				t.Fatalf("unverified receipt completed: %q %v, POSTs=%d", got, err, api.posts)
			}
		})
	}
}

func TestInvestigationReportRejectsUnusableOutput(t *testing.T) {
	for _, kind := range []string{"failed", "timeout", "cancelled", "truncated", "oversized", "private-text", "wrong-type", "duplicate-key", "false-evidence", "wrong-pin"} {
		t.Run(kind, func(t *testing.T) {
			state, api, cfg := reportFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			run := func(ctx context.Context, pin investigator.Approval, snapshot string) (investigator.Result, error) {
				calls++
				good, _ := mockedReport(ctx, pin, snapshot)
				switch kind {
				case "failed":
					return good, fakeReportFailure
				case "timeout":
					return good, context.DeadlineExceeded
				case "cancelled":
					cancel()
				case "truncated":
					good.Text = strings.TrimSuffix(good.Text, "}")
				case "oversized":
					good.Text = strings.Repeat("a", investigator.MaxOutput+1)
				case "private-text":
					good.Text = strings.Replace(good.Text, "manual-review", "private-canary", 1)
				case "wrong-type":
					good.Text = strings.Replace(good.Text, `"version":1`, `"version":"1"`, 1)
				case "duplicate-key":
					good.Text = `{"version":1,` + good.Text[1:]
				case "false-evidence":
					good.Text = investigator.SyntheticReport("")
				case "wrong-pin":
					good.Input.Revision = strings.Repeat("b", 40)
				}
				return good, nil
			}
			for _, ctx := range []context.Context{ctx, context.Background()} {
				got, err := deliverInvestigationReport(ctx, api, cfg, state, executionIssue, reportSnapshot, run)
				if got != ReportNotDelivered || err == nil || strings.Contains(err.Error(), "private-canary") || api.posts != 0 || calls != 1 {
					t.Fatalf("failed run completed or was rerun: %q %v, POSTs=%d runs=%d", got, err, api.posts, calls)
				}
			}
			files, _ := filepath.Glob(filepath.Join(state, "investigation-reports", "*.json"))
			if len(files) != 1 {
				t.Fatalf("journal files: %v", files)
			}
			raw, err := os.ReadFile(files[0])
			if err != nil || strings.Contains(string(raw), "private-canary") {
				t.Fatal("journal missing or leaked raw data")
			}
		})
	}
}

func TestInvestigationReportInterruptedAndLocked(t *testing.T) {
	state, api, cfg := reportFixture(t)
	lock, file, err := lockReportJournal(state, executionRepo, executionIssue)
	if err != nil {
		t.Fatal(err)
	}
	j := reportJournal{Version: 1, Pin: cfg.Approval, IssueID: "fixture", StartedAt: time.Now().UTC(), AttemptedAt: time.Now().UTC()}
	if err := j.save(lock, file); err != nil {
		t.Fatal(err)
	}
	if _, err := deliverInvestigationReport(context.Background(), api, cfg, state, executionIssue, reportSnapshot, nil); !errors.Is(err, errReportState) {
		t.Fatalf("held lock did not block execution: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := deliverInvestigationReport(context.Background(), api, cfg, state, executionIssue, reportSnapshot, nil); got != ReportNotDelivered || !errors.Is(err, errReportFailed) || api.posts != 0 {
		t.Fatalf("interrupted model falsely completed: %q %v", got, err)
	}
}

func TestInvestigationReportRequiresOptInAndFreshAuthorization(t *testing.T) {
	state, api, cfg := reportFixture(t)
	cfg.Enabled = false
	if _, err := deliverInvestigationReport(context.Background(), api, cfg, state, executionIssue, reportSnapshot, nil); !errors.Is(err, errInvestigationNotAdmitted) || api.reads != 0 {
		t.Fatalf("opt-out: %v", err)
	}
	assertOnlyEnableSwitch(t, state)
	cfg.Enabled = true
	if _, err := deliverInvestigationReport(context.Background(), api, cfg, state, executionIssue+1, reportSnapshot, nil); !errors.Is(err, errInvestigationNotAdmitted) || api.reads != 0 {
		t.Fatalf("wrong Issue admitted: %v", err)
	}
	if _, err := DeliverInvestigationReport(context.Background(), api, cfg, state, executionIssue, reportSnapshot); !errors.Is(err, errReportFailed) || api.posts != 0 {
		t.Fatalf("without the sandbox: %v", err)
	}
	state, api, cfg = reportFixture(t)
	run := func(ctx context.Context, pin investigator.Approval, snapshot string) (investigator.Result, error) {
		api.alter = func(issue *github.Issue) { issue.Investigation = github.Conflict }
		return mockedReport(ctx, pin, snapshot)
	}
	if got, err := deliverInvestigationReport(context.Background(), api, cfg, state, executionIssue, reportSnapshot, run); got != ReportNotDelivered || !errors.Is(err, errInvestigationNotAdmitted) || api.posts != 0 {
		t.Fatalf("lost authorization but not stopped: %q %v", got, err)
	}
}

func TestIsolatedInvestigationReportDelivery(t *testing.T) {
	bwrap := os.Getenv("IDD_TEST_BWRAP")
	if bwrap == "" {
		t.Skip("run the disposable investigation VM check for kernel isolation")
	}
	state, api, cfg := reportFixture(t)
	cfg.Backend.Bubblewrap, cfg.Backend.Worker = bwrap, os.Getenv("IDD_TEST_WORKER")
	got, err := DeliverInvestigationReport(context.Background(), api, cfg, state, executionIssue, reportSnapshot)
	if got != ReportDelivered || err != nil || api.posts != 1 || len(api.comments) != 1 {
		t.Fatalf("isolated delivery = %q, %v; POSTs=%d", got, err, api.posts)
	}
	if !strings.Contains(api.comments[0].Body, cfg.Approval.Revision) || !strings.Contains(api.comments[0].Body, "fixture header is present") {
		t.Fatal("report is missing identity or checked observation")
	}
	if _, err := os.Stat(filepath.Join(state, "jobs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("report unexpectedly changed implementation state: %v", err)
	}
	t.Log("one validated report from the packaged isolated worker; no live GitHub writes or implementation state")
}
