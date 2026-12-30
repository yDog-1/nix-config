package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"idd/internal/github"
)

type statusMode uint8

const (
	statusCreate statusMode = iota
	statusExisting
	statusRunningOnly
)

type taskComment struct {
	github.Comment
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

var oldInitialStop = regexp.MustCompile(`^<!-- issue-dev:blocked:[a-f0-9]{32} -->$`)

func taskStatusMarker(task string) string { return "<!-- issue-dev:status:" + task + " -->" }

func (e Engine) readTaskComments(ctx context.Context, number github.Number, observer bool) ([]taskComment, error) {
	raw, err := e.adapter(ctx, "", observer, "issue_comments", number.String())
	if err != nil {
		return nil, err
	}
	var comments []taskComment
	if err := json.Unmarshal([]byte(raw), &comments); err != nil || comments == nil {
		return nil, errors.New("invalid task comments")
	}
	return comments, nil
}

func pickTaskComment(comments []taskComment, task, legacy string) *taskComment {
	var primary, fallback, oldStop *taskComment
	for index := range comments {
		c := &comments[index]
		if c.User == nil || c.User.Type != "User" || !strings.EqualFold(c.User.Login, "yDog-1") {
			continue
		}
		last := c.Body[strings.LastIndexByte(c.Body, '\n')+1:]
		if last == taskStatusMarker(task) && (primary == nil || c.ID < primary.ID) {
			primary = c
		}
		if legacy != "" && last == legacy && (fallback == nil || c.ID < fallback.ID) {
			fallback = c
		}
		if task == "initial" && oldInitialStop.MatchString(last) && (oldStop == nil || c.ID > oldStop.ID) {
			oldStop = c
		}
	}
	if primary != nil {
		return primary
	}
	if fallback != nil {
		return fallback
	}
	return oldStop
}

func (e Engine) writeTaskStatus(ctx context.Context, number github.Number, existing *taskComment, body string, observer bool) error {
	if !e.Enabled() || ctx.Err() != nil || !number.Valid() {
		return errors.New("status delivery disabled or expired")
	}
	if existing == nil {
		_, err := e.adapter(ctx, "", observer, "post_issue_comment", number.String(), body)
		return err
	}
	if existing.Body == body {
		return nil
	}
	_, err := e.adapter(ctx, "", observer, "update_issue_comment", strconv.FormatInt(existing.ID, 10), body)
	return err
}

// publishStatus must run under the corresponding job or reconciliation lock.
// A PR write always requires the observed snapshot, re-read after its comments.
func (e Engine) publishStatus(ctx context.Context, number github.Number, task, body, legacy string, mode statusMode, expectedPR string, observer bool) error {
	return e.publishCheckedStatus(ctx, number, task, body, legacy, mode, expectedPR, observer, nil)
}

func (e Engine) publishCheckedStatus(ctx context.Context, number github.Number, task, body, legacy string, mode statusMode, expectedPR string, observer bool, check func() bool) error {
	comments, err := e.readTaskComments(ctx, number, observer)
	if err != nil {
		return err
	}
	existing := pickTaskComment(comments, task, legacy)
	if existing == nil && mode != statusCreate {
		return nil
	}
	if mode == statusRunningOnly {
		first, _, _ := strings.Cut(existing.Body, "\n")
		if first != "**自動修正: 実行中**" && first != "**自動レビュー: 実行中**" {
			return nil
		}
	}
	body += "\n\n" + taskStatusMarker(task)
	if existing != nil && existing.Body == body {
		return nil
	}
	if task != "initial" {
		if expectedPR == "" || !e.taskOwner(ctx, observer) {
			return errors.New("PR status owner or snapshot not verified")
		}
		fresh, err := e.adapter(ctx, "", observer, "pr_snapshot", number.String())
		if err != nil || fresh != expectedPR {
			return errors.New("PR snapshot changed before status write")
		}
	}
	if check != nil && !check() {
		return errors.New("status authorization changed")
	}
	return e.writeTaskStatus(ctx, number, existing, body, observer)
}

func (e Engine) taskOwner(ctx context.Context, observer bool) bool {
	login, err := e.adapter(ctx, "", observer, "owner_account")
	return err == nil && login == "yDog-1"
}

func (e Engine) InitialDependencies(ctx context.Context, number, parent github.Number) int {
	var report struct {
		Ready, Complete bool
		Links           []string
	}
	raw, err := e.Legacy(ctx, "", "issue_dependencies", number.String())
	if err == nil {
		err = json.Unmarshal([]byte(raw), &report)
	}
	if err == nil && report.Ready {
		return 0
	}
	why, code := "GitHubで前提Issueを取得できませんでした。", 2
	if err == nil {
		why = "前提Issueの一覧が不完全なため、すべての完了を確認できませんでした。"
		if report.Complete {
			why, code = "完了（CLOSED / COMPLETED）していない前提Issueがあります。", 1
		}
	}
	e.Log("%s Issue #%s: %s", e.Repo, number, why)
	body := "**自動初回実装: 前提Issueの確認待ち**\n\n" + why
	if len(report.Links) > 0 {
		body += "\n\n- <" + strings.Join(report.Links, ">\n- <") + ">"
	}
	if err := e.publishInitialWait(ctx, number, parent, body); err != nil {
		e.Log("%s Issue #%s: dependency wait notification deferred", e.Repo, number)
	}
	return code
}

func (e Engine) publishInitialWait(ctx context.Context, number, parent github.Number, body string) error {
	return e.publishCheckedStatus(ctx, number, "initial", body, "", statusCreate, "", false, func() bool {
		return e.taskOwner(ctx, false) && e.initialStillAuthorized(ctx, number, parent, false)
	})
}

func (e Engine) initialStillAuthorized(ctx context.Context, number, parent github.Number, observer bool) bool {
	fresh, err := e.adapter(ctx, "", observer, "issue_snapshot", number.String())
	if err != nil {
		return false
	}
	snapshot, err := parseInitialSnapshot(fresh)
	return err == nil && !*snapshot.HasPR && e.AuthorizeInitial(ctx, fresh, number, parent) == 0
}

func statusRevisionFor(raw string) (string, error) {
	tuple, err := snapshotTuple(raw, "head", "base", "baseOid", "headRef", "issue")
	if err != nil {
		return "", err
	}
	return eventDigest(tuple), nil
}

// The normalizer emits jq's compact JSON. Keep its byte representation for
// fingerprints shared with Bash, including Unicode in Git ref names.
func snapshotTuple(raw string, keys ...string) (string, error) {
	var snapshot map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &snapshot); err != nil {
		return "", err
	}
	values := make([]string, 0, len(keys))
	for _, key := range keys {
		value, ok := snapshot[key]
		if !ok {
			return "", fmt.Errorf("missing status revision field %s", key)
		}
		values = append(values, string(value))
	}
	return "[" + strings.Join(values, ",") + "]", nil
}
