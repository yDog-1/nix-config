package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"idd/internal/github"
)

// VerdictIO is the network and policy boundary. Callers hold the existing PR job
// lock throughout every operation. MergeEnabled checks both enable files.
type VerdictIO interface {
	Enabled() bool
	MergeEnabled() bool
	Snapshot(context.Context, int) (json.RawMessage, error)
	Comments(context.Context, int) (json.RawMessage, error)
	PostComment(context.Context, int, string) error
	UpdateComment(context.Context, string, string) error
	Merge(context.Context, int, string) (json.RawMessage, error)
	Log(string, ...any)
}

// LegacyVerdictIO adapts the narrow shell operations described by its methods.
// Legacy receives stdin as its second argument and the operation as its third.
type LegacyVerdictIO struct {
	Legacy                    func(context.Context, string, string, ...string) (string, error)
	IsEnabled, IsMergeEnabled func() bool
	Logger                    func(string, ...any)
	MergePUT                  func(context.Context, int, string) (json.RawMessage, error)
}

func (a LegacyVerdictIO) Enabled() bool             { return a.IsEnabled() }
func (a LegacyVerdictIO) MergeEnabled() bool        { return a.IsMergeEnabled() }
func (a LegacyVerdictIO) Log(f string, args ...any) { a.Logger(f, args...) }
func (a LegacyVerdictIO) Snapshot(ctx context.Context, n int) (json.RawMessage, error) {
	s, e := a.Legacy(ctx, "", "pr_snapshot", strconv.Itoa(n))
	return json.RawMessage(s), e
}
func (a LegacyVerdictIO) Comments(ctx context.Context, n int) (json.RawMessage, error) {
	s, e := a.Legacy(ctx, "", "issue_comments", strconv.Itoa(n))
	return json.RawMessage(s), e
}
func (a LegacyVerdictIO) PostComment(ctx context.Context, n int, body string) error {
	_, e := a.Legacy(ctx, "", "post_issue_comment", strconv.Itoa(n), body)
	return e
}
func (a LegacyVerdictIO) UpdateComment(ctx context.Context, id, body string) error {
	_, e := a.Legacy(ctx, "", "update_issue_comment", id, body)
	return e
}
func (a LegacyVerdictIO) Merge(ctx context.Context, n int, sha string) (json.RawMessage, error) {
	return a.MergePUT(ctx, n, sha)
}

// ReviewTransaction identifies files already selected and locked by the caller.
type ReviewTransaction struct {
	IO                      VerdictIO
	Repo                    string
	Number                  int
	Job, Record, ResultFile string
}

var headRE = regexp.MustCompile(`^[a-f0-9]{40}$`)
var eventRE = regexp.MustCompile(`^[a-f0-9]{64}$`)

type object map[string]json.RawMessage

func parseObject(raw []byte) (object, error) {
	var v object
	err := json.Unmarshal(raw, &v)
	if err == nil && v == nil {
		err = fmt.Errorf("expected object")
	}
	return v, err
}
func eq(a, b json.RawMessage) bool {
	var x, y any
	d := json.NewDecoder(bytes.NewReader(a))
	d.UseNumber()
	if d.Decode(&x) != nil {
		x = nil
	}
	d = json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if d.Decode(&y) != nil {
		y = nil
	}
	xj, _ := json.Marshal(x)
	yj, _ := json.Marshal(y)
	return bytes.Equal(xj, yj)
}
func fieldString(o object, k string) string { var s string; _ = json.Unmarshal(o[k], &s); return s }
func is(o object, k, value string) bool     { return eq(o[k], json.RawMessage(value)) }
func sameFields(a, b object, names ...string) bool {
	for _, k := range names {
		if !eq(a[k], b[k]) {
			return false
		}
	}
	return true
}
func isNumber(raw json.RawMessage) bool {
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return false
	}
	n, ok := v.(json.Number)
	return ok && n != ""
}
func atomicFile(path string, data []byte) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".verdict-*")
	if e != nil {
		return e
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if e = f.Chmod(0600); e == nil {
		_, e = f.Write(data)
	}
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	if e = os.Rename(tmp, path); e != nil {
		return e
	}
	dir, e := os.Open(filepath.Dir(path))
	if e != nil {
		return e
	}
	defer dir.Close()
	return dir.Sync()
}

const maxMergeReceiptBytes = 8 << 20

func readMergeReceipt(path string) (object, error) {
	data, err := readStateFile(path, maxMergeReceiptBytes)
	if err != nil {
		return nil, err
	}
	v, err := parseObject(data)
	if err != nil {
		return nil, err
	}
	if err := validateMergeReceipt(v); err != nil {
		return nil, err
	}
	return v, nil
}

func validateMergeReceipt(v object) error {
	status := fieldString(v, "status")
	if (status != "proposed" && status != "sent") || !headRE.MatchString(fieldString(v, "head")) {
		return fmt.Errorf("invalid merge receipt status or head")
	}
	return nil
}

func writeVerdict(path string, v object, status string) error {
	s, _ := json.Marshal(status)
	v["status"] = s
	if err := validateMergeReceipt(v); err != nil {
		return err
	}
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	if data.Len() > maxMergeReceiptBytes {
		return fmt.Errorf("merge receipt exceeds %d bytes", maxMergeReceiptBytes)
	}
	return atomicFile(path, data.Bytes())
}

// TryMerge performs at most one PUT, persisting sent before issuing it.
func (t ReviewTransaction) TryMerge(ctx context.Context) error {
	if !t.IO.MergeEnabled() {
		return nil
	}
	approved, e := readMergeReceipt(t.Record + ".merge")
	if e != nil {
		return e
	}
	if !is(approved, "status", `"proposed"`) {
		return nil
	}
	freshRaw, e := t.IO.Snapshot(ctx, t.Number)
	if e != nil {
		t.IO.Log("merge deferred: snapshot unavailable")
		return nil
	}
	fresh, e := parseObject(freshRaw)
	if e != nil || !is(fresh, "trusted", "true") || !is(fresh, "state", `"OPEN"`) || !is(fresh, "draft", "false") || !is(fresh, "mergeReady", "true") || !is(fresh, "repair", "null") || !isNumber(fresh["issue"]) || !sameFields(fresh, approved, "head", "base", "baseOid", "headRef", "issue", "review") {
		t.IO.Log("merge deferred: GitHub gates or revision changed for %s PR #%d", t.Repo, t.Number)
		return nil
	}
	head := fieldString(approved, "head")
	if !t.IO.MergeEnabled() {
		return nil
	}
	if e = writeVerdict(t.Record+".merge", approved, "sent"); e != nil {
		return e
	}
	if !t.IO.MergeEnabled() {
		return writeVerdict(t.Record+".merge", approved, "proposed")
	}
	response, e := t.IO.Merge(ctx, t.Number, head)
	var result object
	if e == nil {
		result, e = parseObject(response)
	}
	if e == nil && is(result, "merged", "true") {
		t.IO.Log("merged %s PR #%d at %s", t.Repo, t.Number, head)
	} else {
		t.IO.Log("merge not confirmed for %s PR #%d; check GitHub (no automatic retry of this verdict)", t.Repo, t.Number)
	}
	return nil
}

// RenderReviewResult accepts only fixed labels, never model-generated prose.
func RenderReviewResult(head, line string) string {
	prefix := "REVIEW-RESULT " + head + " "
	if !strings.HasPrefix(line, prefix) {
		return ""
	}
	verdict := strings.TrimPrefix(line, prefix)
	message := "**自動レビュー: 完了**\n\nレビュー対象: `" + head + "`\n\n"
	if verdict == "NO-FINDINGS" {
		message += "判定: **指摘なし**"
	} else if strings.HasPrefix(verdict, "WITHHELD ") {
		labels := map[string]string{"deployment": "デプロイ検証", "device": "実機検証", "end-to-end": "E2E検証", "tests": "必要なテスト", "head-evidence": "対象HEADでの検証証拠"}
		seen := map[string]bool{}
		for _, k := range strings.Split(strings.TrimPrefix(verdict, "WITHHELD "), ",") {
			if _, ok := labels[k]; !ok {
				return ""
			}
			seen[k] = true
		}
		keys := make([]string, 0, len(seen))
		for k := range seen {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		values := make([]string, 0, len(keys))
		for _, k := range keys {
			values = append(values, labels[k])
		}
		message += "判定: **指摘なし・承認保留**\n\n不足している検証: " + strings.Join(values, "、")
	} else {
		return ""
	}
	return message + "\n\n<!-- issue-dev:review-result:" + head + " -->"
}

// StageReviewResult atomically persists a rendered outcome for later delivery.
func (t ReviewTransaction) StageReviewResult(snapshot json.RawMessage, event string, attempts int, head, line string) error {
	return t.stageReviewResult(snapshot, event, attempts, head, line, nil)
}

func (t ReviewTransaction) stageReviewResult(snapshot json.RawMessage, event string, attempts int, head, line string, hold *reviewHold) error {
	body := RenderReviewResult(head, line)
	if body == "" {
		return nil
	}
	s, e := parseObject(snapshot)
	if e != nil {
		return e
	}
	for k, v := range map[string]any{"event": event, "attempts": attempts, "body": body} {
		s[k], _ = json.Marshal(v)
	}
	out := object{}
	for _, k := range []string{"head", "base", "baseOid", "headRef", "event", "attempts", "body"} {
		if v, ok := s[k]; ok {
			out[k] = v
		} else {
			out[k] = json.RawMessage("null")
		}
	}
	if hold != nil || event == evidenceReviewEvent(head) {
		origin := reviewOrigin(s)
		if origin == "" || !reviewEventMatches(event, origin, head, attempts) {
			return fmt.Errorf("invalid originating review event")
		}
		out["origin"], _ = json.Marshal(origin)
		for _, k := range []string{"number", "issue", "linkedIssue"} {
			out[k] = s[k]
		}
	}
	if hold != nil {
		// Store data, not rendered prose. Revalidate it before publishing.
		delete(out, "body")
		out["line"], _ = json.Marshal(line)
		out["hold"], _ = json.Marshal(hold)
	}
	b, e := json.Marshal(out)
	if e != nil {
		return e
	}
	return atomicFile(t.ResultFile, append(b, '\n'))
}

func reviewOrigin(s object) string {
	if review := fieldString(s, "review"); review != "" {
		return eventDigest("review:" + review)
	}
	return ""
}

func reviewEventMatches(event, origin, head string, attempts int) bool {
	return eventRE.MatchString(origin) && (event == origin || (attempts >= 1 && attempts <= evidenceAttemptLimit && event == evidenceReviewEvent(head)))
}

func resultBound(s object) bool { return s["hold"] != nil || s["origin"] != nil }

func reviewResultJournal(path string, attempt int, status, head string) bool {
	fields, err := prRead(path)
	return err == nil && slices.Equal(fields, []string{strconv.Itoa(attempt), status, "result", head})
}

// FinishSavedReview repairs the event record after a crash following staging.
func (t ReviewTransaction) FinishSavedReview(saved json.RawMessage, attemptLimit int) error {
	s, e := parseObject(saved)
	if e != nil {
		return e
	}
	event, head := fieldString(s, "event"), fieldString(s, "head")
	var attempts int
	if !eventRE.MatchString(event) || !headRE.MatchString(head) || json.Unmarshal(s["attempts"], &attempts) != nil || attempts < 1 || attempts > attemptLimit {
		return fmt.Errorf("invalid saved review")
	}
	path := filepath.Join(t.Job, event+".event")
	if resultBound(s) && !reviewResultJournal(path, attempts, "started", head) {
		// Never replace a different attempt or a terminal state with staged data.
		// Delivery checks that this is still the current completed attempt.
		return nil
	}
	return atomicFile(path, []byte(fmt.Sprintf("%d done result %s\n", attempts, head)))
}

type reviewComment struct {
	ID   json.Number `json:"id"`
	Body string      `json:"body"`
	User struct {
		Type  string `json:"type"`
		Login string `json:"login"`
	} `json:"user"`
}

func selectReviewComment(raw json.RawMessage, legacy string) (*reviewComment, error) {
	var comments []reviewComment
	if err := json.Unmarshal(raw, &comments); err != nil || string(raw) == "null" {
		return nil, fmt.Errorf("invalid comments")
	}
	var current, old *reviewComment
	for i := range comments {
		c := &comments[i]
		if c.User.Type != "User" || !strings.EqualFold(c.User.Login, "ydog-1") {
			continue
		}
		parts := strings.Split(c.Body, "\n")
		marker := parts[len(parts)-1]
		var target **reviewComment
		switch marker {
		case "<!-- issue-dev:status:review -->":
			target = &current
		case legacy:
			target = &old
		default:
			continue
		}
		id, err := strconv.ParseUint(c.ID.String(), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid comment id")
		}
		if *target == nil {
			*target = c
			continue
		}
		best, _ := strconv.ParseUint((*target).ID.String(), 10, 64)
		if id < best {
			*target = c
		}
	}
	if current != nil {
		return current, nil
	}
	return old, nil
}

// DeliverReviewResult retains the pending file on an unconfirmed write.
func (t ReviewTransaction) DeliverReviewResult(ctx context.Context) error {
	saved, e := os.ReadFile(t.ResultFile)
	if e != nil {
		return e
	}
	if e = t.publishReviewResult(ctx, saved); e != nil {
		t.IO.Log("review result comment not confirmed for %s PR #%d; delivery deferred", t.Repo, t.Number)
		return nil
	}
	return os.Remove(t.ResultFile)
}
func (t ReviewTransaction) publishReviewResult(ctx context.Context, raw []byte) error {
	s, e := parseObject(raw)
	if e != nil {
		return e
	}
	head := fieldString(s, "head")
	if !headRE.MatchString(head) {
		return fmt.Errorf("invalid review result")
	}
	var body string
	if rawHold, bound := s["hold"]; bound {
		var h reviewHold
		var snapshot prIntakeSnapshot
		var attempts int
		line := fieldString(s, "line")
		if json.Unmarshal(rawHold, &h) != nil || json.Unmarshal(raw, &snapshot) != nil || json.Unmarshal(s["attempts"], &attempts) != nil ||
			!h.matches(t.Repo, snapshot, fieldString(s, "event"), attempts) || snapshot.Number != github.Number(t.Number) ||
			!strings.HasPrefix(line, "REVIEW-RESULT "+head+" WITHHELD ") {
			return fmt.Errorf("invalid review hold result")
		}
		body = RenderReviewResult(head, line)
		if body == "" {
			return fmt.Errorf("invalid held verdict")
		}
		// Rebuild the public diagnosis, including the fallback, from exact
		// allowlisted tokens. Invalid state cannot be turned into authority.
		detail := "REVIEW-EVIDENCE " + head + " " + h.Criterion + " " + h.Observation
		h = newReviewHold(t.Repo, snapshot, h.Event, h.Attempt, line, detail, h.Reason == "budget-used", publicPolicyReason(h.Reason))
		marker := "\n\n<!-- issue-dev:review-result:"
		i := strings.LastIndex(body, marker)
		body = body[:i] + h.publicExplanation() + body[i:]
	} else if len(s["body"]) == 0 || s["body"][0] != '"' || json.Unmarshal(s["body"], &body) != nil {
		return fmt.Errorf("invalid review result")
	}
	if !t.IO.Enabled() {
		return fmt.Errorf("disabled")
	}
	comments, e := t.IO.Comments(ctx, t.Number)
	if e != nil {
		return e
	}
	existing, e := selectReviewComment(comments, "<!-- issue-dev:review-result:"+head+" -->")
	if e != nil {
		return e
	}
	snapshot, e := t.IO.Snapshot(ctx, t.Number)
	if e != nil {
		return e
	}
	fresh, e := parseObject(snapshot)
	if e != nil || !is(fresh, "trusted", "true") || !is(fresh, "state", `"OPEN"`) || !sameFields(fresh, s, "head", "base", "baseOid", "headRef") {
		return nil
	}
	event, startAttempt := fieldString(s, "event"), ""
	if resultBound(s) {
		var attempts int
		if json.Unmarshal(s["attempts"], &attempts) != nil || attempts < 1 || attempts > 3 {
			return nil
		}
		startAttempt = strconv.Itoa(attempts)
		origin := fieldString(s, "origin")
		if !is(s, "number", strconv.Itoa(t.Number)) || !sameFields(fresh, s, "number", "issue", "linkedIssue") ||
			!reviewEventMatches(event, origin, head, attempts) ||
			!reviewResultJournal(filepath.Join(t.Job, event+".event"), attempts, "done", head) {
			return t.clearReviewStart(event, startAttempt)
		}
		// CI or mergeability can temporarily gate the signal off, without
		// superseding this completed attempt on the same trusted revision.
		current := reviewOrigin(fresh)
		if current == "" {
			return fmt.Errorf("current review signal unavailable")
		}
		if current != origin {
			return t.clearReviewStart(event, startAttempt)
		}
	}
	body += "\n\n<!-- issue-dev:status:review -->"
	if !t.IO.Enabled() {
		return fmt.Errorf("disabled")
	}
	if existing == nil {
		e = t.IO.PostComment(ctx, t.Number, body)
	} else if existing.Body != body {
		if !regexp.MustCompile(`^[1-9][0-9]*$`).MatchString(existing.ID.String()) {
			return fmt.Errorf("invalid comment id")
		}
		e = t.IO.UpdateComment(ctx, existing.ID.String(), body)
	}
	if e != nil {
		return e
	}
	return t.clearReviewStart(event, startAttempt)
}

func (t ReviewTransaction) clearReviewStart(event, attempt string) error {
	start := filepath.Join(t.Job, "review-start")
	data, e := os.ReadFile(start)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return fmt.Errorf("invalid review-start")
	}
	if fields[0] == event && (attempt == "" || (len(fields) > 1 && fields[1] == attempt)) {
		return os.Remove(start)
	}
	return nil
}
