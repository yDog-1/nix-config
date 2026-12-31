package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"idd/internal/command"
	"idd/internal/github"
	"idd/internal/journal"
)

var abandonHead = regexp.MustCompile(`^[0-9a-f]{40}$`)

// The adapter returns null for an ineligible target and a normalized target
// for a complete eligible read. Errors and malformed responses are not null.
func (e Engine) abandonTarget(ctx context.Context, n github.Number) (*journal.AbandonTarget, string, error) {
	raw, err := e.Legacy(ctx, "", "abandon_target", n.String())
	if err != nil {
		return nil, "", err
	}
	if raw == "null" {
		return nil, "", nil
	}
	var t journal.AbandonTarget
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&t) != nil || !json.Valid([]byte(raw)) || t.IssueID == "" || t.Base == "" || !abandonTime(t.ClosedAt) || len(t.Implementations) == 0 || t.PRs == nil {
		return nil, "", errors.New("invalid abandonment target")
	}
	seen := map[uint64]bool{}
	var last uint64
	for _, p := range t.PRs {
		if p == 0 || p > 9999999999 || p <= last {
			return nil, "", errors.New("invalid target PRs")
		}
		seen[p] = true
		last = p
	}
	last = 0
	for _, p := range t.Implementations {
		if p.Number == 0 || p.Number <= last || !seen[p.Number] || !abandonTime(p.ClosedAt) || !abandonHead.MatchString(p.Head) {
			return nil, "", errors.New("invalid implementation")
		}
		last = p.Number
	}
	// Match jq's insertion order in initial_abandon_target for revision hashes.
	type impl struct {
		Number   uint64 `json:"number"`
		ClosedAt string `json:"closedAt"`
		Head     string `json:"head"`
	}
	type ordered struct {
		IssueID         string   `json:"issueId"`
		ClosedAt        string   `json:"closedAt"`
		Base            string   `json:"base"`
		Implementations []impl   `json:"implementations"`
		PRs             []uint64 `json:"prs"`
	}
	v := ordered{IssueID: t.IssueID, ClosedAt: t.ClosedAt, Base: t.Base, PRs: t.PRs}
	for _, p := range t.Implementations {
		v.Implementations = append(v.Implementations, impl{p.Number, p.ClosedAt, p.Head})
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, "", err
	}
	return &t, strings.TrimSuffix(b.String(), "\n"), nil
}
func abandonTime(s string) bool {
	t, err := time.Parse("2006-01-02T15:04:05Z", s)
	return err == nil && t.UTC().Format("2006-01-02T15:04:05Z") == s
}

type abandonComment struct {
	taskComment
	Node string `json:"node_id"`
	Raw  string `json:"-"`
}

func (e Engine) abandonComments(ctx context.Context, n github.Number) ([]abandonComment, error) {
	raw, err := e.Legacy(ctx, "", "issue_comments", n.String())
	if err != nil {
		return nil, err
	}
	var entries []json.RawMessage
	if json.Unmarshal([]byte(raw), &entries) != nil || entries == nil {
		return nil, errors.New("invalid comments")
	}
	c := make([]abandonComment, len(entries))
	for i, entry := range entries {
		if json.Unmarshal(entry, &c[i]) != nil {
			return nil, errors.New("invalid comment")
		}
		var compact bytes.Buffer
		if json.Compact(&compact, entry) != nil {
			return nil, errors.New("invalid comment")
		}
		c[i].Raw = compact.String()
	}
	return c, nil
}
func abandonNotice(c []abandonComment, marker string) *abandonComment {
	base := make([]taskComment, len(c))
	for i := range c {
		base[i] = c[i].taskComment
	}
	found := pickTaskComment(base, "initial", "")
	if found == nil {
		return nil
	}
	for i := range c {
		if c[i].ID == found.ID {
			for _, line := range strings.Split(c[i].Body, "\n") {
				if line == marker {
					return &c[i]
				}
			}
			return nil
		}
	}
	return nil
}

// abandon_command accepts the GraphQL node ID and returns the raw GraphQL
// response. The controller verifies all fields instead of trusting omission.
func (e Engine) abandonCommand(ctx context.Context, t *journal.AbandonTarget, c []abandonComment, notice *abandonComment, cursor string) (*journal.AbandonCommand, error) {
	if notice == nil {
		return nil, nil
	}
	if notice.ID <= 0 || !abandonTime(notice.UpdatedAt) {
		return nil, errors.New("invalid notice")
	}
	after := notice.UpdatedAt
	if t.ClosedAt > after {
		after = t.ClosedAt
	}
	for _, p := range t.Implementations {
		if p.ClosedAt > after {
			after = p.ClosedAt
		}
	}
	var chosen *abandonComment
	for i := range c {
		x := &c[i]
		if x.ID <= notice.ID || x.ID > 9007199254740991 || compareDecimal(strconv.FormatInt(x.ID, 10), cursor) <= 0 || x.User == nil || x.User.Type != "User" || !strings.EqualFold(x.User.Login, "yDog-1") || x.Body != "/agent abandon" || !abandonTime(x.CreatedAt) || x.CreatedAt <= after || x.CreatedAt != x.UpdatedAt {
			continue
		}
		if chosen == nil || x.ID > chosen.ID {
			chosen = x
		}
	}
	if chosen == nil {
		return nil, nil
	}
	if chosen.Node == "" {
		return nil, errors.New("missing comment node")
	}
	raw, err := e.Legacy(ctx, "", "abandon_command", chosen.Node)
	if err != nil {
		return nil, err
	}
	var response struct {
		Errors json.RawMessage `json:"errors"`
		Data   *struct {
			Node json.RawMessage `json:"node"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(raw), &response) != nil || response.Data == nil || len(response.Data.Node) == 0 || (len(response.Errors) > 0 && string(response.Errors) != "[]" && string(response.Errors) != "null") {
		return nil, errors.New("incomplete command read")
	}
	var node struct {
		Type  string `json:"__typename"`
		ID    string `json:"id"`
		Issue *struct {
			ID string `json:"id"`
		} `json:"issue"`
		CreatedAt           string          `json:"createdAt"`
		Body                string          `json:"body"`
		IsMinimized         *bool           `json:"isMinimized"`
		LastEditedAt        json.RawMessage `json:"lastEditedAt"`
		IncludesCreatedEdit *bool           `json:"includesCreatedEdit"`
		Author              *struct {
			Type  string `json:"__typename"`
			Login string `json:"login"`
		} `json:"author"`
	}
	if json.Unmarshal(response.Data.Node, &node) != nil {
		return nil, errors.New("invalid command read")
	}
	if node.Type != "IssueComment" || node.ID != chosen.Node || node.Issue == nil || node.Issue.ID != t.IssueID || node.CreatedAt != chosen.CreatedAt || node.Body != "/agent abandon" || node.IsMinimized == nil || *node.IsMinimized || string(node.LastEditedAt) != "null" || node.IncludesCreatedEdit == nil || *node.IncludesCreatedEdit || node.Author == nil || node.Author.Type != "User" || !strings.EqualFold(node.Author.Login, "yDog-1") {
		return nil, nil
	}
	return &journal.AbandonCommand{ID: uint64(chosen.ID), Notice: uint64(notice.ID), Node: chosen.Node, At: chosen.CreatedAt}, nil
}
func (e Engine) requireIdleWorkers(ctx context.Context, n github.Number, prs []uint64) error {
	tabs := []string{"issue#" + n.String()}
	for _, p := range prs {
		tabs = append(tabs, fmt.Sprintf("pr#%d", p))
	}
	for _, tab := range tabs {
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		raw, err := command.Run(c, "hc", "ls", "--json", "--label", "herdr.tab="+e.Repo+"/"+tab)
		cancel()
		if err != nil {
			return fmt.Errorf("%s worker inventory unavailable: %w", tab, err)
		}
		var x struct {
			Terminals json.RawMessage `json:"terminals"`
		}
		if json.Unmarshal([]byte(raw), &x) != nil || !bytes.Equal(bytes.TrimSpace(x.Terminals), []byte("[]")) {
			return fmt.Errorf("%s worker is live or herdr inventory is incomplete", tab)
		}
	}
	return nil
}

// ReconcileAbandonment requires the repository and issue locks, in that order.
func (e Engine) ReconcileAbandonment(ctx context.Context, n github.Number, job *journal.LockedJob) error {
	if !n.Valid() || !github.ValidRepo(e.Repo) {
		return errors.New("invalid issue or repository")
	}
	exists, err := job.AbandonmentExists()
	if err != nil {
		return err
	}
	if exists {
		return e.PublishAbandoned(ctx, n, job)
	}
	r, hash, err := job.AbandonableInitial()
	if err != nil {
		return nil
	}
	target, raw, err := e.abandonTarget(ctx, n)
	if err != nil {
		return err
	}
	if target == nil {
		return nil
	}
	novel := false
	for _, p := range target.Implementations {
		key := fmt.Sprintf("%d@%s", p.Number, p.ClosedAt)
		found := false
		for _, old := range r.ClosedPRs {
			if old == key {
				found = true
			}
		}
		if !found {
			novel = true
		}
	}
	if !novel {
		return nil
	}
	marker := "<!-- issue-dev:abandon:" + eventDigest(hash+":"+raw) + " -->"
	comments, err := e.abandonComments(ctx, n)
	if err != nil {
		return err
	}
	notice := abandonNotice(comments, marker)
	var cmd *journal.AbandonCommand
	if notice != nil {
		cmd, err = e.abandonCommand(ctx, target, comments, notice, r.Cursor)
		if err != nil {
			return err
		}
		if cmd == nil {
			return nil
		}
	}
	if !e.taskOwner(ctx, false) {
		return errors.New("owner account not verified")
	}
	locks, err := e.LockAbandonmentPRs(ctx, target.PRs, time.Now())
	if err != nil {
		return nil
	}
	defer locks.Close()
	if e.requireIdleWorkers(ctx, n, target.PRs) != nil {
		return nil
	}
	comments, err = e.abandonComments(ctx, n)
	if err != nil {
		return err
	}
	confirmed := abandonNotice(comments, marker)
	if notice == nil {
		if confirmed != nil {
			return nil
		}
		fresh, freshRaw, err := e.abandonTarget(ctx, n)
		if err != nil {
			return err
		}
		if fresh == nil || raw != freshRaw || !e.Enabled() {
			return nil
		}
		base := make([]taskComment, len(comments))
		for i := range comments {
			base[i] = comments[i].taskComment
		}
		current := pickTaskComment(base, "initial", "")
		var prs []string
		for _, p := range target.Implementations {
			prs = append(prs, fmt.Sprintf("- #%d (`%s`)", p.Number, p.Head))
		}
		msg := "**自動初回実装: 未マージで停止**\n\n終了した実装PR:\n" + strings.Join(prs, "\n") + "\n\n予約を放棄するには、オーナーがこの通知の後に `/agent abandon` だけを新しいコメントとして投稿してください。\n\n" + marker + "\n" + taskStatusMarker("initial")
		return e.writeTaskStatus(ctx, n, current, msg, false)
	}
	if confirmed == nil || !reflect.DeepEqual(*notice, *confirmed) {
		return nil
	}
	again, err := e.abandonCommand(ctx, target, comments, notice, r.Cursor)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(cmd, again) {
		return nil
	}
	fresh, freshRaw, err := e.abandonTarget(ctx, n)
	if err != nil {
		return err
	}
	if fresh == nil || raw != freshRaw || !e.Enabled() {
		return nil
	}
	a := journal.Abandonment{Version: 1, Repo: e.Repo, Issue: uint64(n), Journal: hash, Target: *target, Command: *cmd}
	if err = job.CreateAbandonment(a); err != nil {
		return err
	}
	e.Log("%s Issue #%s: initial implementation abandoned by owner", e.Repo, n)
	return e.PublishAbandoned(ctx, n, job)
}

func (e Engine) PublishAbandoned(ctx context.Context, n github.Number, job *journal.LockedJob) error {
	target, _, err := e.abandonTarget(ctx, n)
	if err != nil {
		return err
	}
	if target == nil {
		return errors.New("abandonment target unavailable")
	}
	a, err := job.ReadAbandonment(e.Repo, uint64(n), *target)
	if err != nil {
		return err
	}
	if !e.taskOwner(ctx, false) {
		return errors.New("owner account not verified")
	}
	var prs []string
	for _, p := range a.Target.Implementations {
		prs = append(prs, fmt.Sprintf("#%d", p.Number))
	}
	return e.publishStatus(ctx, n, "initial", "**自動初回実装: 放棄済み**\n\nオーナーの指示で予約を終了しました。未マージの実装PR: "+strings.Join(prs, ", ")+"。完了や再試行にはなりません。", "", statusCreate, "", false)
}
