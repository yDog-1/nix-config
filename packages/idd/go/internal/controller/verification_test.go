package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/github"
	"idd/internal/investigator"
	"idd/internal/verification"
)

type verificationGitHub struct {
	*reportGitHub
	current       github.VerificationRequest
	blocked       bool
	extraComments int
}

func (f *verificationGitHub) VerifyEvidenceRequest(_ context.Context, r github.VerificationRequest) (int, error) {
	count := 1 + len(f.comments) + f.extraComments // original request plus report(s)
	if r != f.current || count > github.VerificationCommentLimit {
		return 0, fakeReportFailure
	}
	return count, nil
}

func (f *verificationGitHub) DependenciesReady(context.Context, github.Number) (bool, error) {
	return !f.blocked, nil
}

func verificationProjection(t *testing.T, missing int, defect bool, refusal string) string {
	t.Helper()
	p := verification.Fixture{Replies: make([]*verification.Reply, verification.FixtureCount)}
	allow := func(id string) *verification.Reply {
		return &verification.Reply{Status: 200, Body: fmt.Sprintf(`{"request_id":%q,"lease":"synthetic-lease"}`, id)}
	}
	refuse := func(id string) *verification.Reply {
		return &verification.Reply{Status: 403, Body: fmt.Sprintf(`{"request_id":%q,"error":"policy_denied"}`, id)}
	}
	for i := missing; i < verification.FixtureCount; i++ {
		p.Replies[i] = allow(verification.FixtureID(i))
		if i == verification.FixtureCount-1 && defect {
			p.Replies[i] = refuse(verification.FixtureID(i))
		}
	}
	switch refusal {
	case "explicit-refusal":
		p.Refusal = refuse("refusal-control")
	case "timeout":
		p.Refusal = refuse("refusal-control")
		p.Refusal.AfterTicks = 3
	case "wrong-request":
		p.Refusal = refuse("unrelated-request")
	case "accepted":
		p.Refusal = allow("refusal-control")
	case "missing":
	default:
		t.Fatalf("unsupported test case %q", refusal)
	}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + "\n"
}

func verificationFixture(t *testing.T, kind github.VerificationTarget, projection string) (string, *verificationGitHub, VerificationConfig) {
	t.Helper()
	state, api, report := reportFixture(t)
	r := github.VerificationRequest{
		Kind: kind, Repo: report.Approval.Repo, Number: executionIssue,
		TargetID: "TARGET_fixture", RequestID: "IC_fixture", AttemptKey: strings.Repeat("a", 32), Revision: report.Approval.Revision, BaseRef: "main",
		Profile: verification.Profile, Categories: verification.Categories,
		EvidencePath: "tests/verification-fixture.json", FixtureSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(projection))),
	}
	if kind == github.VerifyPR {
		r.Base = strings.Repeat("b", 40)
	}
	return state, &verificationGitHub{reportGitHub: api, current: r}, VerificationConfig{
		Enabled: true, Allowlist: []string{r.Repo}, Request: r,
	}
}

func mockVerification(_ context.Context, pin investigator.Approval, projection string) (investigator.Result, error) {
	return investigator.Result{JobID: "verification-" + strings.Repeat("a", 32), Input: pin, Text: verification.WorkerOutput(projection)}, nil
}

func TestVerificationSyntheticOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name           string
		missing        int
		defect         bool
		input, refusal string
		outcome        verification.Outcome
	}{
		{"eighteen tests and known refusal", 0, false, "explicit-refusal", "known-refusal", verification.Passed},
		{"eighteen test identities but missing proof", 18, false, "explicit-refusal", "known-refusal", verification.Incomplete},
		{"all positives pass but late refusal is ambiguous", 0, false, "timeout", "ambiguous", verification.Incomplete},
		{"refusal for another request is ambiguous", 0, false, "wrong-request", "ambiguous", verification.Incomplete},
		{"missing refusal observation", 0, false, "missing", "missing", verification.Incomplete},
		{"synthetic defect despite missing evidence", 1, true, "timeout", "ambiguous", verification.Defect},
		{"unexpected acceptance", 0, false, "accepted", "unexpected-acceptance", verification.Defect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projection := verificationProjection(t, tc.missing, tc.defect, tc.input)
			state, api, cfg := verificationFixture(t, github.VerifyIssue, projection)
			got, err := deliverVerification(context.Background(), api, cfg, state, projection, mockVerification)
			if err != nil || got.Delivery != ReportDelivered || got.Outcome != tc.outcome || got.Revision != cfg.Request.Revision ||
				got.Summary == nil || got.Summary.Refusal != tc.refusal || api.posts != 1 {
				t.Fatalf("verification = %+v, %v; posts=%d", got, err, api.posts)
			}
			body := api.comments[0].Body
			for _, want := range []string{cfg.Request.Revision, cfg.Request.RequestID, cfg.Request.EvidencePath, cfg.Request.FixtureSHA256, "fixture-01", "fixture-18", tc.refusal, string(tc.outcome)} {
				if !strings.Contains(body, want) {
					t.Errorf("report lacks %q", want)
				}
			}
			if strings.Contains(body, projection) || strings.Contains(body, "issue-dev:investigation-report") {
				t.Fatal("raw input or wrong work type in report")
			}
		})
	}
}

// The helper creates a local synthetic repository whose commit really contains
// the approved fixture. Neither the test API nor the worker has a remote.
func verificationRepo(t *testing.T, cfg *VerificationConfig, api *verificationGitHub, projection string) func(...string) string {
	t.Helper()
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "--object-format=sha1")
	if err := os.Mkdir(filepath.Join(repo, "tests"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, cfg.Request.EvidencePath), []byte(projection), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "tests")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fixture")
	cfg.Request.Revision = git("rev-parse", "HEAD")
	cfg.GitDir = filepath.Join(repo, ".git")
	api.current = cfg.Request
	return git
}

func TestVerificationDurableReceiptWithoutSourceCommit(t *testing.T) {
	ctx := context.Background()
	projection := verificationProjection(t, 0, false, "explicit-refusal")
	state, api, cfg := verificationFixture(t, github.VerifyPR, projection)
	git := verificationRepo(t, &cfg, api, projection)
	head := cfg.Request.Revision
	var attempted string
	api.post = func(body string) error { attempted = body; return fakeReportFailure }
	runs := 0
	run := func(ctx context.Context, pin investigator.Approval, input string) (investigator.Result, error) {
		runs++
		return mockVerification(ctx, pin, input)
	}
	call := func() (VerificationResult, error) { return deliverVerification(ctx, api, cfg, state, projection, run) }
	for i := 0; i < 2; i++ {
		if got, err := call(); got.Delivery != ReportUncertain || got.Summary != nil || !errors.Is(err, errReportReceipt) || runs != 1 || api.posts != 1 {
			t.Fatalf("ambiguous delivery = %+v, %v; runs=%d posts=%d", got, err, runs, api.posts)
		}
	}
	_ = api.record(attempted)
	api.current.Revision = strings.Repeat("f", 40)
	if got, err := call(); got.Delivery != ReportUncertain || got.Summary != nil || err == nil {
		t.Fatalf("stale run settled: %+v, %v", got, err)
	}
	api.current = cfg.Request
	for i := 0; i < 2; i++ {
		if got, err := call(); got.Delivery != ReportDelivered || got.Outcome != verification.Passed || err != nil || api.posts != 1 || runs != 1 {
			t.Fatalf("receipt/repeat = %+v, %v; runs=%d posts=%d", got, err, runs, api.posts)
		}
	}
	oldBody := api.comments[0].Body
	api.current.RequestID = "IC_new"
	api.current.AttemptKey = strings.Repeat("b", 32)
	cfg.Request = api.current
	api.post = api.record
	for i := 0; i < 2; i++ {
		if got, err := call(); got.Delivery != ReportDelivered || got.Outcome != verification.Passed || err != nil || api.posts != 2 || runs != 2 {
			t.Fatalf("new request on the same revision = %+v, %v; runs=%d posts=%d", got, err, runs, api.posts)
		}
	}
	if oldBody == api.comments[1].Body || !strings.Contains(api.comments[1].Body, verificationMarkerScope(cfg.Request)) {
		t.Fatal("replacement request did not get an independent receipt")
	}
	if git("rev-parse", "HEAD") != head || git("status", "--porcelain") != "" {
		t.Fatal("verification changed the source repository")
	}
	for _, dir := range []string{"jobs", "investigation-reports"} {
		if _, err := os.Stat(filepath.Join(state, dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected state directory %s: %v", dir, err)
		}
	}
	if files, err := filepath.Glob(filepath.Join(state, "verification-reports", "*.json")); err != nil || len(files) != 2 {
		t.Fatalf("expected two separate durable attempts: %v, %v", files, err)
	}
}

func TestVerificationFixtureReallyComesFromPinnedRevision(t *testing.T) {
	ctx := context.Background()
	projection := verificationProjection(t, 0, false, "explicit-refusal")
	state, api, cfg := verificationFixture(t, github.VerifyIssue, projection)
	git := verificationRepo(t, &cfg, api, projection)
	path := filepath.Join(filepath.Dir(cfg.GitDir), cfg.Request.EvidencePath)
	if err := os.WriteFile(path, []byte("uncommitted contents\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := readVerificationFixture(ctx, cfg); err != nil || got != projection {
		t.Fatalf("read dirty worktree instead of the pinned blob: %v", err)
	}
	missing := cfg
	missing.Request.EvidencePath = "tests/missing-at-pin.json"
	if err := os.WriteFile(filepath.Join(filepath.Dir(cfg.GitDir), missing.Request.EvidencePath), []byte(projection), 0600); err != nil {
		t.Fatal(err)
	}
	mismatch := cfg
	mismatch.Request.FixtureSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte("uncommitted contents\n")))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing-at-pin.json", path); err != nil {
		t.Fatal(err)
	}
	git("add", cfg.Request.EvidencePath)
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "symlink is not a fixture")
	symlink := cfg
	symlink.Request.Revision = git("rev-parse", "HEAD")
	symlink.Request.FixtureSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte("missing-at-pin.json")))
	for name, test := range map[string]VerificationConfig{"missing": missing, "mismatch": mismatch, "symlink": symlink} {
		t.Run(name, func(t *testing.T) {
			api.current = test.Request
			got, err := DeliverVerification(ctx, api, test, state)
			if !errors.Is(err, errVerificationManual) || got.Summary != nil || got.Outcome != "" || api.posts != 0 {
				t.Fatalf("unverified blob = %+v, %v; posts=%d", got, err, api.posts)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(state, "verification-reports")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unverified fixture claimed an attempt: %v", err)
	}
}

func TestVerificationRejectsAnotherValidFixtureAtSameRevision(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []github.VerificationTarget{github.VerifyIssue, github.VerifyPR} {
		t.Run(string(kind), func(t *testing.T) {
			approved := verificationProjection(t, 0, false, "timeout")
			alternate := verificationProjection(t, 0, false, "explicit-refusal")
			state, api, cfg := verificationFixture(t, kind, approved)
			git := verificationRepo(t, &cfg, api, approved)
			const otherPath = "tests/other-valid-fixture.json"
			if err := os.WriteFile(filepath.Join(filepath.Dir(cfg.GitDir), otherPath), []byte(alternate), 0600); err != nil {
				t.Fatal(err)
			}
			git("add", otherPath)
			git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "include both fixtures")
			cfg.Request.Revision = git("rev-parse", "HEAD")
			api.current = cfg.Request // owner comment approves only the incomplete fixture
			swapped := cfg
			swapped.Request.EvidencePath = otherPath
			swapped.Request.FixtureSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(alternate)))
			bytes, err := readVerificationFixture(ctx, swapped)
			if err != nil || bytes != alternate {
				t.Fatalf("alternate fixture isn't a valid pinned blob: %v", err)
			}
			if summary, ok := verification.Evaluate(bytes); !ok || summary.Outcome != verification.Passed {
				t.Fatal("alternate fixture would not flip the approved fixture's verdict")
			}
			got, err := deliverVerification(ctx, api, swapped, state, bytes, nil) // must not launch
			if !errors.Is(err, errInvestigationNotAdmitted) || got.Summary != nil || api.posts != 0 {
				t.Fatalf("alternate fixture = %+v, %v; posts=%d", got, err, api.posts)
			}
			got, err = deliverVerification(ctx, api, cfg, state, approved, mockVerification)
			if err != nil || got.Delivery != ReportDelivered || got.Outcome != verification.Incomplete || api.posts != 1 {
				t.Fatalf("approved fixture = %+v, %v; posts=%d", got, err, api.posts)
			}
		})
	}
}

func TestVerificationExecutionFailuresNeverRerun(t *testing.T) {
	projection := verificationProjection(t, 0, false, "explicit-refusal")
	for _, tc := range []struct {
		name    string
		want    error
		outcome verification.Outcome
	}{
		{"environment", errReportEnvironment, verification.EnvironmentFailure},
		{"cancelled", errReportCancelled, ""},
		{"forged result", errReportInvalid, ""},
		{"wrong SHA", errReportInvalid, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, api, cfg := verificationFixture(t, github.VerifyIssue, projection)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runs := 0
			run := func(ctx context.Context, pin investigator.Approval, input string) (investigator.Result, error) {
				runs++
				result, _ := mockVerification(ctx, pin, input)
				switch tc.name {
				case "environment":
					return investigator.Result{}, investigator.ErrUnavailable
				case "cancelled":
					cancel()
				case "forged result":
					result.Text += "\n/agent merge"
				case "wrong SHA":
					result.Input.Revision = strings.Repeat("c", 40)
				}
				return result, nil
			}
			for _, c := range []context.Context{ctx, context.Background()} {
				got, err := deliverVerification(c, api, cfg, state, projection, run)
				if !errors.Is(err, tc.want) || got.Outcome != tc.outcome || got.Delivery != ReportNotDelivered || got.Summary != nil || api.posts != 0 || runs != 1 {
					t.Fatalf("failed run = %+v, %v; runs=%d posts=%d", got, err, runs, api.posts)
				}
			}
			if tc.want == errReportEnvironment {
				cfg.Request.RequestID, cfg.Request.AttemptKey = "IC_after_environment_failure", strings.Repeat("c", 32)
				api.current = cfg.Request
				got, err := deliverVerification(context.Background(), api, cfg, state, projection, mockVerification)
				if err != nil || got.Delivery != ReportDelivered || got.Outcome != verification.Passed || api.posts != 1 {
					t.Fatalf("fresh authorization could not collect evidence after failure: %+v, %v", got, err)
				}
			}
		})
	}
}

func TestVerificationDeniedOrStale(t *testing.T) {
	projection := verificationProjection(t, 0, false, "explicit-refusal")
	for name, change := range map[string]func(*VerificationConfig, *verificationGitHub){
		"disabled":                 func(c *VerificationConfig, _ *verificationGitHub) { c.Enabled = false },
		"no allowlist":             func(c *VerificationConfig, _ *verificationGitHub) { c.Allowlist = nil },
		"unapproved profile":       func(c *VerificationConfig, _ *verificationGitHub) { c.Request.Profile = "bash" },
		"unapproved evidence":      func(c *VerificationConfig, _ *verificationGitHub) { c.Request.Categories += ",release" },
		"unsafe link":              func(c *VerificationConfig, _ *verificationGitHub) { c.Request.EvidencePath = "tests/../secret" },
		"wrong digest":             func(c *VerificationConfig, _ *verificationGitHub) { c.Request.FixtureSHA256 = strings.Repeat("f", 64) },
		"unsupported prerequisite": func(_ *VerificationConfig, api *verificationGitHub) { api.blocked = true },
		"wrong target ID":          func(_ *VerificationConfig, api *verificationGitHub) { api.current.TargetID = "OLD" },
		"full conversation": func(_ *VerificationConfig, api *verificationGitHub) {
			api.extraComments = github.VerificationCommentLimit - 1
		},
	} {
		t.Run(name, func(t *testing.T) {
			state, api, cfg := verificationFixture(t, github.VerifyIssue, projection)
			change(&cfg, api)
			if got, err := deliverVerification(context.Background(), api, cfg, state, projection, nil); err == nil || got.Summary != nil || api.posts != 0 {
				t.Fatalf("denied request = %+v, %v", got, err)
			}
		})
	}
	state, api, cfg := verificationFixture(t, github.VerifyIssue, projection)
	_ = api.record(markerFor(verificationMarkerScope(cfg.Request), strings.Repeat("a", 32)))
	if _, err := deliverVerification(context.Background(), api, cfg, state, projection, nil); !errors.Is(err, errReportReceipt) || api.posts != 0 {
		t.Fatalf("preexisting comment was not rejected: %v", err)
	}
	state, api, cfg = verificationFixture(t, github.VerifyIssue, projection)
	stale := func(ctx context.Context, pin investigator.Approval, input string) (investigator.Result, error) {
		api.current.Revision = strings.Repeat("d", 40)
		return mockVerification(ctx, pin, input)
	}
	if got, err := deliverVerification(context.Background(), api, cfg, state, projection, stale); err == nil || got.Summary != nil || api.posts != 0 {
		t.Fatalf("stale evidence delivered: %+v, %v", got, err)
	}
}

func TestIsolatedVerificationDelivery(t *testing.T) {
	bwrap := os.Getenv("IDD_TEST_BWRAP")
	if bwrap == "" {
		t.Skip("run the disposable investigation VM check for kernel isolation")
	}
	for _, tc := range []struct {
		kind    github.VerificationTarget
		refusal string
		want    verification.Outcome
	}{
		{github.VerifyIssue, "explicit-refusal", verification.Passed},
		{github.VerifyPR, "timeout", verification.Incomplete},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			projection := verificationProjection(t, 0, false, tc.refusal)
			state, api, cfg := verificationFixture(t, tc.kind, projection)
			verificationRepo(t, &cfg, api, projection)
			api.extraComments = github.VerificationCommentLimit - 2
			cfg.Backend.Bubblewrap, cfg.Backend.Worker = bwrap, os.Getenv("IDD_TEST_WORKER")
			got, err := DeliverVerification(context.Background(), api, cfg, state)
			if err != nil || got.Delivery != ReportDelivered || got.Outcome != tc.want || api.posts != 1 {
				t.Fatalf("isolated verification = %+v, %v; posts=%d", got, err, api.posts)
			}
		})
	}
}
