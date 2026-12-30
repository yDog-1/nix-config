package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"idd/internal/github"
	"idd/internal/statedir"
)

const (
	investigationMarker  = "<!-- issue-dev:status:investigation -->"
	investigationCursor  = "cursor"
	investigationReceipt = "create-attempted"
)

// InvestigationAPI deliberately does not expose worker launches, worktrees,
// or writes outside the Issue's status comment.
type InvestigationAPI interface {
	InvestigationQueue(context.Context) ([]github.Number, error)
	Issue(context.Context, github.Number) (github.Issue, error)
	DependenciesReady(context.Context, github.Number) (bool, error)
	OwnerAccount(context.Context) (bool, error)
	Comments(context.Context, github.Number) ([]github.Comment, error)
	PostStatus(context.Context, github.Number, string) error
	PatchStatus(context.Context, int64, string) error
}

type Investigation struct {
	State, Repo string
	API         InvestigationAPI
	Stderr      io.Writer
}

func (i Investigation) log(format string, args ...any) {
	fmt.Fprintf(i.Stderr, "issue-dev "+format+"\n", args...)
}

func enabled(state string) bool {
	info, err := os.Stat(filepath.Join(state, "enabled"))
	return err == nil && info.Mode().IsRegular()
}

// Run performs status-only preflight. Cursor movement is separate from
// claiming the receipt that prevents duplicate creation after a lost response.
func (i Investigation) Run(ctx context.Context) int {
	return i.run(ctx, (*statedir.Locked).CreateReceipt)
}

func (i Investigation) run(ctx context.Context, createReceipt func(*statedir.Locked, string) error) int {
	if !enabled(i.State) {
		return 0
	}
	if !github.ValidRepo(i.Repo) {
		return 2
	}
	deadline := time.Now().Add(24 * time.Second)
	jobs := filepath.Join(i.State, "jobs", i.Repo)
	dir := filepath.Join(jobs, "investigations")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return 1
	}
	lock, err := statedir.TryLock(dir, "lock")
	if errors.Is(err, statedir.ErrBusy) {
		return 0
	}
	if err != nil {
		return 1
	}
	defer lock.Close()
	cursor, err := readInvestigationCursor(lock)
	if err != nil {
		return 1
	}
	queue, err := i.API.InvestigationQueue(ctx)
	if err != nil {
		i.log("%s: investigation queue unavailable or incomplete", i.Repo)
		return 1
	}
	for _, number := range queue {
		if !number.Valid() {
			return 1
		}
	}
	// The normalizer returns ascending numbers. Rotate, retaining its order.
	index := slices.IndexFunc(queue, func(n github.Number) bool { return n > cursor })
	if index < 0 {
		index = 0
	}
	failed := 0
	for visit := 0; visit < len(queue) && visit < 8; visit++ {
		// A candidate can make six requests. Leave their whole watchdog
		// allowance before starting it (including each request's kill grace).
		if ctx.Err() != nil || !enabled(i.State) || time.Until(deadline) < 18*time.Second {
			break
		}
		number := queue[(index+visit)%len(queue)]
		if err := lock.Replace(investigationCursor, number.String()+"\n"); err != nil {
			return 1
		}
		attempted, err := i.notice(ctx, jobs, number, createReceipt)
		if attempted {
			if err != nil {
				i.log("%s Issue #%s: investigation status delivery unconfirmed", i.Repo, number)
				return 1
			}
			return failed
		}
		if err != nil {
			i.log("%s Issue #%s: investigation status deferred", i.Repo, number)
			failed = 1
		}
	}
	return failed
}

func readInvestigationCursor(lock *statedir.Locked) (github.Number, error) {
	raw, err := lock.Read(investigationCursor, 64)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	line, ok := strings.CutSuffix(raw, "\n")
	line = strings.Trim(line, " \t")
	n, err := strconv.ParseInt(line, 10, 64)
	if !ok || err != nil || !github.Number(n).Valid() || github.Number(n).String() != line {
		return 0, errors.New("unknown investigation cursor format")
	}
	return github.Number(n), nil
}

func (i Investigation) notice(ctx context.Context, jobs string, number github.Number, createReceipt func(*statedir.Locked, string) error) (bool, error) {
	observed, err := i.API.Issue(ctx, number)
	if err != nil || observed.Investigation == "" {
		return false, err
	}
	dir := filepath.Join(jobs, "investigation-"+number.String())
	if err := os.MkdirAll(dir, 0700); err != nil {
		return false, err
	}
	job, err := statedir.TryLock(dir, "lock")
	if errors.Is(err, statedir.ErrBusy) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer job.Close()

	body, err := i.investigationBody(ctx, observed, number)
	if err != nil {
		return false, err
	}
	comments, err := i.API.Comments(ctx, number)
	if err != nil {
		return false, err
	}
	comment := existingInvestigationComment(comments)
	if comment != nil && comment.Body == body {
		return false, nil
	}
	if comment == nil {
		present, err := job.Exists(investigationReceipt)
		if err != nil {
			return false, err
		}
		if present {
			i.log("%s Issue #%s: investigation status comment not observed; no duplicate POST", i.Repo, number)
			return false, errors.New("unsettled investigation receipt")
		}
	}
	owner, err := i.API.OwnerAccount(ctx)
	if err != nil || !owner {
		return false, errors.New("GitHub owner account not verified")
	}
	fresh, err := i.API.Issue(ctx, number)
	if err != nil || !fresh.SameSnapshot(observed) || !enabled(i.State) {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if comment != nil {
		return true, i.API.PatchStatus(ctx, comment.ID, body)
	}
	if err := createReceipt(job, investigationReceipt); err != nil {
		return false, err
	}
	if !enabled(i.State) || ctx.Err() != nil {
		// Only undo the receipt when this worker knows it never called gh.
		return false, job.Remove(investigationReceipt)
	}
	return true, i.API.PostStatus(ctx, number, body)
}

func (i Investigation) investigationBody(ctx context.Context, observed github.Issue, number github.Number) (string, error) {
	const marker = "\n\n" + investigationMarker
	switch observed.Investigation {
	case github.Conflict:
		return "**自動調査: 停止（label-conflict）**\n\n`agent:investigate` を `agent:ready` または `agent:autopilot` と併用できません。" + marker, nil
	case github.Requested:
		if observed.HasPR {
			return "**自動調査: 停止（associated-pr）**\n\n対応するPRがあるため、自動調査を開始しません。" + marker, nil
		}
		ready, err := i.API.DependenciesReady(ctx, number)
		if err != nil || !ready {
			return "**自動調査: 前提Issueの確認待ち**\n\nすべての前提Issueの完了を確認できませんでした。" + marker, nil
		}
		return "**自動調査: 停止（sandbox-unavailable）**\n\n認証情報とホストから分離された調査環境が未実装です。調査は開始していません。" + marker, nil
	default:
		return "", errors.New("unknown investigation state")
	}
}

func existingInvestigationComment(comments []github.Comment) *github.Comment {
	var best *github.Comment
	for _, comment := range comments {
		if comment.User == nil || comment.User.Type != "User" || !strings.EqualFold(comment.User.Login, "yDog-1") {
			continue
		}
		last := comment.Body[strings.LastIndexByte(comment.Body, '\n')+1:]
		if last == investigationMarker && (best == nil || comment.ID < best.ID) {
			selected := comment
			best = &selected
		}
	}
	return best
}
