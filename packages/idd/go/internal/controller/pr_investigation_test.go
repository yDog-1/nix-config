package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/github"
	"idd/internal/investigator"
)

type prReportGitHub struct {
	*reportGitHub
	current       github.PRInvestigationRequest
	extraComments int
}

func (f *prReportGitHub) commentCount() int {
	return 1 + f.extraComments + len(f.comments) // includes the request comment
}

func (f *prReportGitHub) VerifyPRInvestigation(_ context.Context, r github.PRInvestigationRequest) (int, error) {
	if r != f.current || f.commentCount() > github.PRInvestigationCommentLimit {
		return 0, fakeReportFailure
	}
	return f.commentCount(), nil
}

func prReportFixture(t *testing.T) (string, *prReportGitHub, PRInvestigationReportConfig) {
	t.Helper()
	state, api, cfg := reportFixture(t)
	r := github.PRInvestigationRequest{
		Repo: executionRepo, Number: executionIssue, PRID: "PR_fixture", RequestID: "IC_fixture",
		Head: cfg.Approval.Revision, BaseRef: "main", Base: strings.Repeat("b", 40), Scope: github.PRInvestigationScope,
	}
	return state, &prReportGitHub{reportGitHub: api, current: r}, PRInvestigationReportConfig{cfg, r}
}

func TestPRInvestigationSameHeadAndFreshHead(t *testing.T) {
	state, api, cfg := prReportFixture(t)
	runs := 0
	run := func(ctx context.Context, pin investigator.Approval, snapshot string) (investigator.Result, error) {
		runs++
		return mockedReport(ctx, pin, snapshot)
	}
	call := func() (ReportDelivery, error) {
		return deliverPRInvestigationReport(context.Background(), api, cfg, state, reportSnapshot, run)
	}
	for i := 0; i < 2; i++ {
		if got, err := call(); got != ReportDelivered || err != nil || runs != 1 || api.posts != 1 {
			t.Fatalf("initial/repeated request = %q, %v; runs=%d posts=%d", got, err, runs, api.posts)
		}
	}
	body := api.comments[0].Body
	for _, want := range []string{"PR #" + cfg.Request.Number.String(), cfg.Request.Head, cfg.Request.Base, cfg.Request.Scope, cfg.Request.RequestID} {
		if !strings.Contains(body, want) {
			t.Errorf("report missing identity component %q", want)
		}
	}
	api.current.RequestID = "IC_same_head_repeat"
	cfg.Request = api.current
	if _, err := call(); !errors.Is(err, errReportState) || runs != 1 || api.posts != 1 {
		t.Fatalf("different receipt on same HEAD: %v", err)
	}
	api.current.RequestID = "IC_fixture"
	cfg.Request = api.current
	api.current.Head = strings.Repeat("c", 40)
	if got, err := call(); got == ReportDelivered || !errors.Is(err, errInvestigationNotAdmitted) || runs != 1 || api.posts != 1 {
		t.Fatalf("stale HEAD admitted: %q, %v", got, err)
	}
	api.current.RequestID = "IC_fresh_head"
	cfg.Request, cfg.Approval.Revision = api.current, api.current.Head
	if got, err := call(); got != ReportDelivered || err != nil || runs != 2 || api.posts != 2 {
		t.Fatalf("fresh HEAD request = %q, %v; runs=%d posts=%d", got, err, runs, api.posts)
	}
}

func TestPRInvestigationWrongTarget(t *testing.T) {
	for name, change := range map[string]func(*PRInvestigationReportConfig){
		"repo":    func(c *PRInvestigationReportConfig) { c.Request.Repo = "yDog-1/other" },
		"number":  func(c *PRInvestigationReportConfig) { c.Request.Number++ },
		"node ID": func(c *PRInvestigationReportConfig) { c.Request.PRID = "PR_other" },
		"base":    func(c *PRInvestigationReportConfig) { c.Request.Base = strings.Repeat("c", 40) },
		"scope":   func(c *PRInvestigationReportConfig) { c.Request.Scope = "arbitrary-command" },
	} {
		t.Run(name, func(t *testing.T) {
			state, api, cfg := prReportFixture(t)
			change(&cfg)
			if _, err := deliverPRInvestigationReport(context.Background(), api, cfg, state, reportSnapshot, nil); !errors.Is(err, errInvestigationNotAdmitted) || api.posts != 0 {
				t.Fatalf("wrong target admitted: %v", err)
			}
		})
	}
}

func TestPRInvestigationStoppedOrChangedDuringWorker(t *testing.T) {
	for _, terminate := range []bool{true, false} {
		state, api, cfg := prReportFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		runs := 0
		run := func(ctx context.Context, pin investigator.Approval, snapshot string) (investigator.Result, error) {
			runs++
			if terminate {
				cancel()
			} else {
				api.current.Head = strings.Repeat("c", 40)
			}
			return mockedReport(ctx, pin, snapshot)
		}
		got, err := deliverPRInvestigationReport(ctx, api, cfg, state, reportSnapshot, run)
		cancel()
		if got != ReportNotDelivered || err == nil || api.posts != 0 || runs != 1 {
			t.Fatalf("changed/cancelled request = %q, %v; runs=%d posts=%d", got, err, runs, api.posts)
		}
		if terminate {
			if _, err := deliverPRInvestigationReport(context.Background(), api, cfg, state, reportSnapshot, nil); !errors.Is(err, errReportFailed) || api.posts != 0 {
				t.Fatalf("cancelled attempt rerun or delivered: %v", err)
			}
		}
	}
}

func TestPRInvestigationUncertainDelivery(t *testing.T) {
	state, api, cfg := prReportFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var attempted string
	api.post = func(body string) error {
		attempted = body
		cancel()
		return fakeReportFailure
	}
	if got, err := deliverPRInvestigationReport(ctx, api, cfg, state, reportSnapshot, mockedReport); got != ReportUncertain || !errors.Is(err, errReportReceipt) || api.posts != 1 {
		t.Fatalf("unconfirmed POST = %q, %v; posts=%d", got, err, api.posts)
	}
	resume := func() (ReportDelivery, error) {
		return deliverPRInvestigationReport(context.Background(), api, cfg, state, reportSnapshot, nil)
	}
	if got, err := resume(); got != ReportUncertain || !errors.Is(err, errReportReceipt) || api.posts != 1 {
		t.Fatalf("unconfirmed POST retried or adopted = %q, %v; posts=%d", got, err, api.posts)
	}
	_ = api.record(attempted)
	api.current.Base = strings.Repeat("c", 40)
	if got, err := resume(); got != ReportUncertain || !errors.Is(err, errInvestigationNotAdmitted) || api.posts != 1 {
		t.Fatalf("stale target settled uncertain POST = %q, %v; posts=%d", got, err, api.posts)
	}
	api.current = cfg.Request
	if got, err := resume(); got != ReportDelivered || err != nil || api.posts != 1 {
		t.Fatalf("matching receipt did not settle POST = %q, %v; posts=%d", got, err, api.posts)
	}
}

func TestPRInvestigationFinalCommentSlot(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		name := "immediate receipt"
		if interrupted {
			name = "receipt after interruption"
		}
		t.Run(name, func(t *testing.T) {
			state, api, cfg := prReportFixture(t)
			api.extraComments = github.PRInvestigationCommentLimit - 2
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if interrupted {
				api.post = func(body string) error {
					_ = api.record(body)
					cancel()
					return fakeReportFailure
				}
			}
			got, err := deliverPRInvestigationReport(ctx, api, cfg, state, reportSnapshot, mockedReport)
			if interrupted {
				if got != ReportUncertain || !errors.Is(err, errReportReceipt) {
					t.Fatalf("interrupted write = %q, %v", got, err)
				}
				got, err = deliverPRInvestigationReport(context.Background(), api, cfg, state, reportSnapshot, nil)
			}
			if got != ReportDelivered || err != nil || api.posts != 1 || api.commentCount() != github.PRInvestigationCommentLimit {
				t.Fatalf("final slot = %q, %v; posts=%d comments=%d", got, err, api.posts, api.commentCount())
			}
		})
	}
}

func TestPRInvestigationFullConversation(t *testing.T) {
	state, api, cfg := prReportFixture(t)
	api.extraComments = github.PRInvestigationCommentLimit - 1
	ctx := context.Background()
	if got, err := deliverPRInvestigationReport(ctx, api, cfg, state, reportSnapshot, nil); got != ReportNotDelivered || !errors.Is(err, errReportCapacity) || api.posts != 0 {
		t.Fatalf("full conversation = %q, %v; posts=%d", got, err, api.posts)
	}

	api.extraComments--
	fillDuringRun := func(ctx context.Context, pin investigator.Approval, snapshot string) (investigator.Result, error) {
		api.extraComments++
		return mockedReport(ctx, pin, snapshot)
	}
	if got, err := deliverPRInvestigationReport(ctx, api, cfg, state, reportSnapshot, fillDuringRun); got != ReportNotDelivered || !errors.Is(err, errReportCapacity) || api.posts != 0 {
		t.Fatalf("capacity changed before POST = %q, %v; posts=%d", got, err, api.posts)
	}
	api.extraComments--
	if got, err := deliverPRInvestigationReport(ctx, api, cfg, state, reportSnapshot, nil); got != ReportDelivered || err != nil || api.posts != 1 {
		t.Fatalf("resuming when room is available = %q, %v; posts=%d", got, err, api.posts)
	}
}

func TestPRInvestigationConflictingReport(t *testing.T) {
	state, api, cfg := prReportFixture(t)
	_ = api.record("unmatched report\n" + markerFor(reportMarkerPrefix+"-pr:"+cfg.Request.Head, strings.Repeat("d", 32)))
	if got, err := deliverPRInvestigationReport(context.Background(), api, cfg, state, reportSnapshot, nil); got != ReportNotDelivered || !errors.Is(err, errReportReceipt) || api.posts != 0 {
		t.Fatalf("preexisting report accepted: %q %v", got, err)
	}
}

func TestIsolatedPRInvestigationReportDelivery(t *testing.T) {
	bwrap := os.Getenv("IDD_TEST_BWRAP")
	if bwrap == "" {
		t.Skip("run the disposable investigation VM check for kernel isolation")
	}
	state, api, cfg := prReportFixture(t)
	api.extraComments = github.PRInvestigationCommentLimit - 2
	cfg.Backend.Bubblewrap, cfg.Backend.Worker = bwrap, os.Getenv("IDD_TEST_WORKER")
	got, err := DeliverPRInvestigationReport(context.Background(), api, cfg, state, reportSnapshot)
	if got != ReportDelivered || err != nil || api.posts != 1 || len(api.comments) != 1 {
		t.Fatalf("isolated PR delivery = %q, %v; posts=%d", got, err, api.posts)
	}
	if _, err := os.Stat(filepath.Join(state, "jobs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("report unexpectedly changed implementation state: %v", err)
	}
}
