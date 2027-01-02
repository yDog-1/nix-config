package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"idd/internal/github"
	"idd/internal/statedir"
)

type evidenceStatus string

const (
	evidenceNeeded   evidenceStatus = "evidence-needed"
	evidenceWaiting  evidenceStatus = "waiting"
	evidenceVerified evidenceStatus = "verified"
	evidenceManual   evidenceStatus = "manual-required"
)

type evidenceCriterion struct {
	gap, acceptance, expected string
	profile                   bool
}

// Only catalog text can reach GitHub. A reviewer's selection is a diagnosis,
// never a grant. In particular the fixture profile cannot prove CLI delivery.
var evidenceCriteria = map[string]evidenceCriterion{
	"verification-cli-delivery":  {"end-to-end", "IDD's packaged verification CLI delivers reports to authorized Issues and PRs", "Synthetic packaged CLI integration: Issue and PR delivery, readback and durable receipt", false},
	"synthetic-fixture-coverage": {"tests", "The IDD synthetic verification profile accepts every pinned fixture response", "synthetic-fixtures-v1: fixture-01 through fixture-18 pass", true},
	"synthetic-refusal-control":  {"tests", "The IDD synthetic verification profile observes the pinned refusal control", "synthetic-fixtures-v1: refusal-control returns known-refusal", true},
}

var evidenceObservations = map[string]string{
	"missing":     "No matching evidence was available",
	"incomplete":  "The observed evidence did not cover the required boundary",
	"not-passing": "The observed evidence did not pass",
}

type reviewHold struct {
	Repo, Head, Base, BaseRef, HeadRef, Event string
	PR, Issue, LinkedIssue                    github.Number
	Attempt                                   int
	Criterion, Observation                    string
	Status                                    evidenceStatus
	Reason                                    string
}

func reviewIdentity(repo string, s prIntakeSnapshot, event string, attempt int) reviewHold {
	return reviewHold{Repo: repo, Head: s.Head, Base: s.BaseOid, BaseRef: s.Base, HeadRef: s.HeadRef,
		Event: event, PR: s.Number, Issue: s.Issue, LinkedIssue: s.LinkedIssue, Attempt: attempt}
}

func (h reviewHold) matches(repo string, s prIntakeSnapshot, event string, attempt int) bool {
	i := reviewIdentity(repo, s, event, attempt)
	h.Criterion, h.Observation, h.Status, h.Reason = "", "", "", ""
	return h == i && github.ValidRepo(h.Repo) && h.PR.Valid() && headRE.MatchString(h.Head) &&
		headRE.MatchString(h.Base) && eventRE.MatchString(event) && attempt >= 1 && attempt <= 3
}

func newReviewHold(repo string, s prIntakeSnapshot, event string, attempt int, line, detail string, followup bool, policyReason string) reviewHold {
	h := reviewIdentity(repo, s, event, attempt)
	h.Status, h.Reason = evidenceManual, "detail-unavailable"
	prefix := "REVIEW-RESULT " + s.Head + " WITHHELD "
	fields := strings.Split(detail, " ")
	if len(fields) != 4 || fields[0] != "REVIEW-EVIDENCE" || fields[1] != s.Head {
		return h
	}
	c, ok := evidenceCriteria[fields[2]]
	if !ok || evidenceObservations[fields[3]] == "" || !slices.Contains(strings.Split(strings.TrimPrefix(line, prefix), ","), c.gap) {
		return h
	}
	h.Criterion, h.Observation = fields[2], fields[3]
	switch {
	case followup:
		h.Reason = "budget-used"
	case !c.profile || line != prefix+c.gap:
		h.Reason = "manual-boundary"
	case policyReason != "":
		h.Reason = policyReason
	default:
		h.Status, h.Reason = evidenceNeeded, "owner-request"
	}
	return h
}

var evidenceReasons = map[string]string{
	"detail-unavailable": "The review did not supply a valid structured criterion and observation for this attempt. Ask the reviewer to identify the changed component, exact acceptance criterion and observable evidence.",
	"budget-used":        "The one evidence-triggered review for this HEAD has already been used. Independent human review is needed.",
	"manual-boundary":    "The remaining acceptance needs human input or evidence outside the approved synthetic profile. The profile cannot validate this boundary on its own.",
	"check-policy":       "The owner-maintained workflow/job policy or exact-HEAD check inventory is missing, incomplete or ambiguous. Confirm the required check identities and classifications.",
	"required-check":     "A required PR check has not passed. Confirm passing evidence for every required PR check at this HEAD.",
	"release-check":      "A separate release validation is outstanding. Confirm it in its approved release scope; a supplemental rehearsal is not a substitute.",
	"ordinary-gates":     "The ordinary PR review gates are not currently satisfied. Confirm the PR state and CI; supplemental results cannot waive those gates.",
	"owner-request":      "This boundary has a supported synthetic profile. It needs an explicit owner-authorized request for this review attempt; this report does not authorize execution.",
}

func publicPolicyReason(reason string) string {
	switch reason {
	case "owner-request", "manual-boundary", "budget-used":
		return ""
	case "required-check", "release-check", "ordinary-gates":
		return reason
	default:
		return "check-policy"
	}
}

func (h reviewHold) publicExplanation() string {
	reason := evidenceReasons[h.Reason]
	if reason == "" {
		reason = evidenceReasons["detail-unavailable"]
	}
	status := evidenceManual
	if h.Status == evidenceNeeded && h.Reason == "owner-request" {
		status = evidenceNeeded
	}
	text := fmt.Sprintf("\n\nVerification: **%s**", status)
	if eventRE.MatchString(h.Event) && h.Attempt >= 1 && h.Attempt <= 3 {
		text += fmt.Sprintf(" · review `%s` · attempt %d", h.Event, h.Attempt)
	}
	if c, ok := evidenceCriteria[h.Criterion]; ok && evidenceObservations[h.Observation] != "" {
		text += "\n\n- Unmet criterion: " + c.acceptance + "\n- Expected evidence: " + c.expected + "\n- Observed: " + evidenceObservations[h.Observation] + "."
	} else {
		text += "\n\n- Unmet criterion and expected check identity: unavailable.\n- Observed: no usable structured evidence explanation for this revision and attempt."
	}
	return text + "\n\n" + reason
}

func readEvidenceState[T any](path string) (T, error) {
	var v T
	raw, err := readStateFile(path, 8<<10)
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(raw, &v); err == nil {
		encoded, err := json.Marshal(v)
		if err == nil && bytes.Equal(append(encoded, '\n'), raw) {
			return v, nil
		}
	}
	return v, errors.New("invalid review evidence state")
}

func writeEvidenceState(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return atomicFile(path, append(data, '\n'))
}

type evidenceCheckID struct{ Workflow, Mode, Job string }
type checkRule struct {
	evidenceCheckID
	Class string
}

type ordinaryCheckPolicy struct {
	Reason string
	Rules  []checkRule
}

type ordinaryCheckState struct {
	Blockers []string
	Release  string
}
type evidenceCheck struct {
	evidenceCheckID
	Outcome   string
	PRMatched bool
}

var workflowNodeID = regexp.MustCompile(`^[A-Za-z0-9_+=/-]{1,128}$`)
var workflowMode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

const pullRequestMode = "pull_request"

// Local owner configuration, never read from a PR tree or comment. Share the
// parser between the ordinary CI adapter and the evidence-review gate.
func loadOrdinaryCheckPolicy(state, repo string) ordinaryCheckPolicy {
	if !filepath.IsAbs(state) || !github.ValidRepo(repo) {
		return ordinaryCheckPolicy{Reason: "policy-unavailable"}
	}
	b, err := readStateFile(filepath.Join(state, "review-check-policy", repo+".tsv"), 16<<10)
	if errors.Is(err, os.ErrNotExist) {
		return ordinaryCheckPolicy{Reason: "policy-missing"}
	}
	if err != nil {
		return ordinaryCheckPolicy{Reason: "policy-unavailable"}
	}
	if !utf8.Valid(b) {
		return ordinaryCheckPolicy{Reason: "policy-invalid"}
	}
	var rules []checkRule
	seen := map[evidenceCheckID]bool{}
	required := false
	for _, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 || !workflowNodeID.MatchString(f[1]) || !workflowMode.MatchString(f[2]) || strings.TrimSpace(f[3]) != f[3] || f[3] == "" || strings.IndexFunc(f[3], unicode.IsControl) >= 0 ||
			(f[0] != "required" && f[0] != "supplemental" && f[0] != "release") || (f[0] == "required" && f[2] != pullRequestMode) {
			return ordinaryCheckPolicy{Reason: "policy-invalid"}
		}
		id := evidenceCheckID{f[1], f[2], f[3]}
		if seen[id] {
			return ordinaryCheckPolicy{Reason: "policy-invalid"}
		}
		seen[id] = true
		rules = append(rules, checkRule{id, f[0]})
		required = required || f[0] == "required"
	}
	if !required {
		return ordinaryCheckPolicy{Reason: "policy-invalid"}
	}
	return ordinaryCheckPolicy{Rules: rules}
}

func reviewCheckPolicy(state, repo string, s prIntakeSnapshot) string {
	cfg := loadOrdinaryCheckPolicy(state, repo)
	if cfg.Reason != "" || len(s.ReviewChecks) == 0 {
		return "check-policy"
	}
	policy := map[evidenceCheckID]string{}
	for _, rule := range cfg.Rules {
		policy[rule.evidenceCheckID] = rule.Class
	}
	seen := map[evidenceCheckID]string{}
	for _, row := range s.ReviewChecks {
		if policy[row.evidenceCheckID] == "" || seen[row.evidenceCheckID] != "" || (row.Mode == pullRequestMode && !row.PRMatched) ||
			!slices.Contains([]string{"success", "neutral", "pending", "failure"}, row.Outcome) {
			return "check-policy"
		}
		seen[row.evidenceCheckID] = row.Outcome
	}
	release := false
	for id, class := range policy {
		if class == "required" && seen[id] != "success" {
			return "required-check"
		}
		release = release || (class == "release" && seen[id] != "success")
	}
	if s.OrdinaryCI != nil && len(s.OrdinaryCI.Blockers) != 0 {
		return "check-policy"
	}
	if release || (s.OrdinaryCI != nil && s.OrdinaryCI.Release != "passing" && s.OrdinaryCI.Release != "not-configured") {
		return "release-check"
	}
	if s.Review == nil || *s.Review == "" || s.Repair != nil || s.Draft == nil || *s.Draft {
		return "ordinary-gates"
	}
	return ""
}

const evidenceAttemptLimit = 3

// The slot is keyed by PR job and HEAD, not the request, receipt, review signal
// or clock. Retry only a durable confirmation that no reviewer launched.
func evidenceReviewEvent(head string) string { return eventDigest("evidence-review:" + head) }

func evidenceAttempts(job, head string) (int, bool) {
	fields, err := prRead(filepath.Join(job, evidenceReviewEvent(head)+".event"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, true
	}
	if err != nil || len(fields) != 4 || fields[1] != "started" || fields[2] != "not-launched" || fields[3] != head ||
		len(fields[0]) != 1 || fields[0][0] < '1' || fields[0][0] > '0'+evidenceAttemptLimit {
		return 0, false
	}
	n := int(fields[0][0] - '0')
	return n, n < evidenceAttemptLimit
}

func evidenceSlotAbsent(job, head string) bool {
	_, err := os.Lstat(filepath.Join(job, evidenceReviewEvent(head)+".event"))
	return errors.Is(err, os.ErrNotExist)
}

type reviewEvidenceReceipt struct {
	Hold       reviewHold
	RequestKey string
	Status     evidenceStatus
}

// The diagnosis records what was known when the review ran. Admission and
// scheduling both check policy and checks afresh; their previous blockers are
// not permanent. Unsupported boundaries and consumed review slots stay terminal.
func (h reviewHold) supportsEvidence() bool {
	if !evidenceCriteria[h.Criterion].profile || evidenceObservations[h.Observation] == "" {
		return false
	}
	if h.Status == evidenceNeeded {
		return h.Reason == "owner-request"
	}
	return h.Status == evidenceManual && slices.Contains([]string{"check-policy", "required-check", "release-check", "ordinary-gates"}, h.Reason)
}

func receiptMatches(h reviewHold, receipt reviewEvidenceReceipt) bool {
	return receipt.Status == evidenceVerified && receipt.Hold == h && eventRE.MatchString(receipt.RequestKey) && h.supportsEvidence()
}

func completedHold(job string, h reviewHold) bool {
	f, err := prRead(filepath.Join(job, h.Event+".event"))
	return err == nil && slices.Equal(f, []string{fmt.Sprint(h.Attempt), "done", "result", h.Head})
}

func (e Engine) evidencePlan(s prIntakeSnapshot, p PRPlan) (int, bool) {
	if s.Number != p.Number || !headRE.MatchString(s.Head) || reviewCheckPolicy(e.State, e.Repo, s) != "" {
		return 0, false
	}
	attempts, available := evidenceAttempts(p.Job, s.Head)
	return attempts, available && e.confirmedReviewEvidence(s, p.Job, p.Event)
}

func (e Engine) confirmedReviewEvidence(s prIntakeSnapshot, job, event string) bool {
	record := filepath.Join(job, event+".event")
	h, err := readEvidenceState[reviewHold](record + ".hold")
	if err != nil || !h.matches(e.Repo, s, event, h.Attempt) || !completedHold(job, h) {
		return false
	}
	r, err := readEvidenceState[reviewEvidenceReceipt](record + ".receipt")
	if err != nil || !receiptMatches(h, r) {
		return false
	}
	waiting, err := readEvidenceState[reviewEvidenceReceipt](record + ".waiting-" + r.RequestKey)
	r.Status = evidenceWaiting
	return err == nil && waiting == r
}

func (e Engine) VerificationReviewSnapshot(ctx context.Context, n github.Number) (string, error) {
	return e.Legacy(ctx, "", "pr_snapshot", n.String())
}

type reviewVerification struct {
	cfg         VerificationConfig
	job, record string
	hold        reviewHold
	waiting     reviewEvidenceReceipt
}

// Hold the same locks as the PR worker across admission, verification and
// receipt publication so a scheduler cannot consume a partial result.
func lockReviewVerification(ctx context.Context, cfg VerificationConfig, state string) (*reviewVerification, func(), error) {
	r := cfg.Request
	job := filepath.Join(state, "jobs", r.Repo, "pr-"+r.Number.String())
	reconcile, err := statedir.TryLock(job, "reconcile.lock")
	if err != nil {
		return nil, nil, errVerificationManual
	}
	lock, err := statedir.TryLock(job, "lock")
	if err != nil {
		reconcile.Close()
		return nil, nil, errVerificationManual
	}
	close := func() { lock.Close(); reconcile.Close() }
	v := &reviewVerification{cfg: cfg, job: job, record: filepath.Join(job, r.ReviewEvent+".event")}
	v.hold, err = readEvidenceState[reviewHold](v.record + ".hold")
	if err != nil || !v.current(ctx, state) {
		close()
		return nil, nil, errVerificationManual
	}
	v.waiting = reviewEvidenceReceipt{Hold: v.hold, RequestKey: eventDigest(r.RequestID), Status: evidenceWaiting}
	if receipt, err := readEvidenceState[reviewEvidenceReceipt](v.record + ".receipt"); !errors.Is(err, os.ErrNotExist) &&
		(err != nil || !receiptMatches(v.hold, receipt) || receipt.RequestKey != v.waiting.RequestKey) {
		close()
		return nil, nil, errVerificationManual
	}
	return v, close, nil
}

func (v *reviewVerification) current(ctx context.Context, state string) bool {
	r := v.cfg.Request
	if ctx.Err() != nil || v.cfg.ReviewSnapshot == nil || !enabled(state) || !evidenceSlotAbsent(v.job, r.Revision) || !completedHold(v.job, v.hold) ||
		!v.hold.supportsEvidence() || r.Criterion != v.hold.Criterion {
		return false
	}
	raw, err := v.cfg.ReviewSnapshot(ctx, r.Number)
	var s prIntakeSnapshot
	if err != nil || json.Unmarshal([]byte(raw), &s) != nil || !s.Trusted || s.State != "OPEN" || s.Number != r.Number ||
		s.Head != r.Revision || s.BaseOid != r.Base || s.Base != r.BaseRef || s.Review == nil || eventDigest("review:"+*s.Review) != r.ReviewEvent ||
		!v.hold.matches(r.Repo, s, r.ReviewEvent, r.ReviewAttempt) || reviewCheckPolicy(state, r.Repo, s) != "" {
		return false
	}
	_, err = os.Lstat(filepath.Join(v.job, "review-result.pending"))
	return errors.Is(err, os.ErrNotExist)
}

func (v *reviewVerification) markWaiting() error {
	path := v.record + ".waiting-" + v.waiting.RequestKey
	existing, err := readEvidenceState[reviewEvidenceReceipt](path)
	if errors.Is(err, os.ErrNotExist) {
		return writeEvidenceState(path, v.waiting)
	}
	if err != nil || existing != v.waiting {
		return errVerificationManual
	}
	return nil
}

func (v *reviewVerification) markVerified() error {
	r := v.waiting
	r.Status = evidenceVerified
	existing, err := readEvidenceState[reviewEvidenceReceipt](v.record + ".receipt")
	if errors.Is(err, os.ErrNotExist) {
		return writeEvidenceState(v.record+".receipt", r)
	}
	if err != nil || existing != r {
		return errVerificationManual
	}
	return nil
}
