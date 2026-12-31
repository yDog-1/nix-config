package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"idd/internal/github"
	"idd/internal/journal"
	"idd/internal/statedir"
)

// InitialPlan is a snapshot and must be revalidated under the relevant locks.
type InitialPlan struct {
	Number, Parent                         github.Number
	Snapshot, Job, Event, Record, Dispatch string
	Attempts                               int
}

func (e Engine) PlanInitial(ctx context.Context, number, parent github.Number) (InitialPlan, int) {
	var plan InitialPlan
	if !number.Valid() || (parent != 0 && (!parent.Valid() || parent == number)) || !github.ValidRepo(e.Repo) || e.State == "" {
		return plan, 2
	}
	job := filepath.Join(e.State, "jobs", e.Repo, "issue-"+number.String())
	_, err := os.Lstat(filepath.Join(job, "initial-abandoned"))
	if err == nil {
		// Planning may run without a job lock; any marker prevents dispatch.
		return plan, 1
	}
	if !errors.Is(err, os.ErrNotExist) {
		return plan, 2
	}
	snapshot, err := e.Legacy(ctx, "", "issue_snapshot", number.String())
	if err != nil {
		return plan, 2
	}
	var snap struct {
		HasPR          *bool    `json:"hasPR"`
		Implementation string   `json:"implementation"`
		Closed         []string `json:"closedImplementationPRs"`
	}
	if json.Unmarshal([]byte(snapshot), &snap) != nil || snap.HasPR == nil {
		return plan, 2
	}
	switch snap.Implementation {
	case "none", "closed", "open", "merged", "complete":
	default:
		return plan, 2
	}
	if *snap.HasPR {
		return plan, 1
	}
	if code := e.AuthorizeInitial(ctx, snapshot, number, parent); code != 0 {
		return plan, code
	}
	event := eventDigest("initial")
	path := filepath.Join(job, journal.InitialName())
	data, err := readInitialFile(path)
	attempts := 0
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return plan, 2
	}
	if err == nil {
		record, err := journal.DecodeInitial(string(data))
		if err != nil {
			return plan, 2
		}
		attempts = record.Attempts
		if record.State != journal.Started || attempts >= journal.InitialAttempts || (attempts != 0 && !record.Exited) {
			return plan, 1
		}
		if snap.Implementation == "closed" {
			if len(snap.Closed) == 0 {
				return plan, 2
			}
			for _, closed := range snap.Closed {
				found := false
				for _, prior := range record.ClosedPRs {
					if prior == closed {
						found = true
						break
					}
				}
				if !found {
					return plan, 1
				}
			}
		} else if snap.Implementation == "" {
			return plan, 2
		}
	}
	parentText := ""
	if parent != 0 {
		parentText = parent.String()
	}
	plan = InitialPlan{Number: number, Parent: parent, Snapshot: snapshot, Job: job, Event: event, Record: path, Attempts: attempts,
		Dispatch: eventDigest(event + ":" + parentText + ":" + strings.TrimRight(string(data), "\n"))}
	return plan, 0
}

func readInitialFile(path string) ([]byte, error) {
	return readStateFile(path, 64<<10)
}

func readStateFile(path string, limit int64) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("state file is not regular")
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("state file exceeds %d bytes", limit)
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("state file exceeds %d bytes", limit)
	}
	return data, nil
}

func (e Engine) DetectInitial(ctx context.Context, number github.Number) int {
	if !e.Enabled() {
		return 0
	}
	if _, code := e.PlanInitial(ctx, number, 0); code != 0 {
		if code == 2 {
			return 1
		}
		return 0
	}
	lock, err := e.LockInitialRepo()
	if errors.Is(err, statedir.ErrBusy) {
		return 0
	}
	if err != nil {
		return 1
	}
	plan, code := e.prepareInitial(ctx, number, 0)
	if err := lock.Close(); err != nil {
		return 1
	}
	if code == 2 {
		return 1
	}
	if code != 0 || !e.Enabled() || ctx.Err() != nil {
		return 0
	}
	if err := e.LaunchWorker(ctx, "issue", number, "issue", number, plan.Dispatch, 0); err != nil {
		return 1
	}
	return 0
}

// ScheduleInitial dispatches one candidate or publishes at most one reservation notice.
func (e Engine) ScheduleInitial(ctx context.Context) int {
	if !e.Enabled() {
		return 0
	}
	lock, err := e.LockInitialRepo()
	if errors.Is(err, statedir.ErrBusy) {
		return 0
	}
	if err != nil {
		return 1
	}
	plan, code := e.scheduleInitialLocked(ctx)
	if err := lock.Close(); err != nil {
		return 1
	}
	if code == 2 {
		return 1
	}
	if code != 0 || !e.Enabled() || ctx.Err() != nil {
		return 0
	}
	if err := e.LaunchWorker(ctx, "issue", plan.Number, "issue", plan.Number, plan.Dispatch, plan.Parent); err != nil {
		return 1
	}
	return 0
}

func (e Engine) scheduleInitialLocked(ctx context.Context) (InitialPlan, int) {
	var empty InitialPlan
	inventory := e.InitialInventory(ctx)
	if inventory == 2 {
		return empty, 2
	}
	if inventory == 1 && !e.possibleInitialReservation() {
		return empty, 1
	}
	type waitingCandidate struct{ number, parent, blocker github.Number }
	var waiting []waitingCandidate
	consider := func(number, parent github.Number) (InitialPlan, int) {
		blocker, code := e.InitialSlot(ctx, number, 0, false, 0)
		if code == 1 && blocker != 0 && blocker != number {
			waiting = append(waiting, waitingCandidate{number, parent, blocker})
		}
		if code != 0 {
			return empty, code
		}
		if inventory != 0 {
			return empty, 1
		}
		return e.prepareInitialCandidate(ctx, number, parent)
	}
	raw, err := e.Legacy(ctx, "", "initial-queue")
	if err != nil {
		return empty, 2
	}
	var queue struct {
		Ready   []github.Number `json:"ready"`
		Parents []github.Number `json:"parents"`
	}
	if json.Unmarshal([]byte(raw), &queue) != nil || queue.Ready == nil || queue.Parents == nil || !validInitialNumbers(queue.Ready) || !validInitialNumbers(queue.Parents) {
		return empty, 2
	}
	for _, n := range queue.Ready {
		plan, code := consider(n, 0)
		if code != 1 {
			if code == 2 && inventory == 1 {
				return empty, 1
			}
			return plan, code
		}
	}
	var choices []InitialPlan
	for _, parent := range queue.Parents {
		raw, err := e.Legacy(ctx, "", "autopilot-parent", parent.String())
		if err != nil {
			return empty, 2
		}
		var grant github.ParentGrant
		if json.Unmarshal([]byte(raw), &grant) != nil || grant.ID == "" || grant.Children == nil {
			return empty, 2
		}
		seen := make(map[github.Number]bool)
		for _, child := range grant.Children {
			if !child.Number.Valid() || child.ID == "" || child.Number == parent || seen[child.Number] {
				return empty, 2
			}
			seen[child.Number] = true
			choices = append(choices, InitialPlan{Number: child.Number, Parent: parent})
		}
	}
	sort.Slice(choices, func(i, j int) bool {
		return choices[i].Number < choices[j].Number || (choices[i].Number == choices[j].Number && choices[i].Parent < choices[j].Parent)
	})
	for _, choice := range choices {
		plan, code := consider(choice.Number, choice.Parent)
		if code != 1 {
			if code == 2 && inventory == 1 {
				return empty, 1
			}
			return plan, code
		}
	}
	for _, w := range waiting {
		if e.publishInitialReservation(ctx, w.number, w.parent, w.blocker) {
			break
		}
	}
	return empty, 1
}

func validInitialNumbers(numbers []github.Number) bool {
	seen := make(map[github.Number]bool, len(numbers))
	for _, n := range numbers {
		if !n.Valid() || seen[n] {
			return false
		}
		seen[n] = true
	}
	return true
}

// prepareInitial runs under the repository lock and holds the candidate lock
// across dependency checks. The worker reselects using Dispatch.
func (e Engine) prepareInitial(ctx context.Context, number, parent github.Number) (InitialPlan, int) {
	var empty InitialPlan
	if !e.Enabled() || ctx.Err() != nil {
		return empty, 1
	}
	_, code := e.InitialSlot(ctx, number, 0, false, 0)
	if code != 0 {
		return empty, code
	}
	if code = e.InitialInventory(ctx); code != 0 {
		return empty, code
	}
	plan, code := e.prepareInitialCandidate(ctx, number, parent)
	if code != 0 {
		return empty, 1
	}
	return plan, 0
}

func (e Engine) prepareInitialCandidate(ctx context.Context, number, parent github.Number) (InitialPlan, int) {
	var empty InitialPlan
	if !e.Enabled() || ctx.Err() != nil {
		return empty, 1
	}
	plan, code := e.PlanInitial(ctx, number, parent)
	if code != 0 {
		return empty, code
	}
	if err := os.MkdirAll(plan.Job, 0700); err != nil {
		return empty, 2
	}
	job, err := statedir.TryLock(plan.Job, "lock")
	if errors.Is(err, statedir.ErrBusy) {
		return empty, 1
	}
	if err != nil {
		return empty, 2
	}
	code = e.InitialDependencies(ctx, number, parent)
	if code == 0 {
		plan, code = e.PlanInitial(ctx, number, parent)
		if code == 0 {
			e.clearInitialReservation(ctx, number, parent)
		}
	}
	if err := job.Close(); err != nil {
		return empty, 2
	}
	if code != 0 {
		return empty, code
	}
	return plan, 0
}

// LockInitialRepo uses the same nonblocking flock inode as the Bash scheduler.
// The state directory and its ancestors must be trusted.
func (e Engine) LockInitialRepo() (*statedir.Locked, error) {
	if e.State == "" || !github.ValidRepo(e.Repo) {
		return nil, errors.New("invalid initial lock path")
	}
	dir := filepath.Join(e.State, "jobs", e.Repo)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return statedir.TryLock(dir, "initial.lock")
}

// InitialSlot requires the repository lock. held and otherHeld identify job
// locks already held by the caller. Abandonment markers require verification.
func (e Engine) InitialSlot(ctx context.Context, candidate, held github.Number, explicit bool, otherHeld github.Number) (github.Number, int) {
	if !candidate.Valid() || !github.ValidRepo(e.Repo) || e.State == "" {
		return 0, 2
	}
	jobs := filepath.Join(e.State, "jobs", e.Repo)
	sessions := filepath.Join(e.State, "sessions", e.Repo)
	candidateFile := filepath.Join(jobs, "issue-"+candidate.String(), journal.InitialName())
	data, err := readInitialFile(candidateFile)
	if err == nil {
		record, err := journal.DecodeInitial(string(data))
		if err != nil {
			return 0, 2
		}
		explicit = explicit || record.Retry == journal.Explicit
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, 2
	}
	seen := make(map[github.Number]bool)
	for _, root := range []string{jobs, sessions} {
		entries, err := os.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, 2
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), "issue-") {
				continue
			}
			info, err := os.Stat(filepath.Join(root, entry.Name()))
			if err != nil {
				return 0, 2
			}
			if !info.IsDir() {
				continue
			}
			s := strings.TrimPrefix(entry.Name(), "issue-")
			num, err := strconv.ParseInt(s, 10, 64)
			n := github.Number(num)
			if err != nil || !n.Valid() || n.String() != s {
				return 0, 2
			}
			if seen[n] {
				continue
			}
			seen[n] = true
			jobDir := filepath.Join(jobs, entry.Name())
			jobInfo, err := os.Stat(jobDir)
			hasJob := err == nil && jobInfo.IsDir()
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return 0, 2
			}
			var lock *statedir.Locked
			if hasJob && n != held && n != otherHeld {
				lock, err = statedir.TryLock(jobDir, "lock")
				if errors.Is(err, statedir.ErrBusy) {
					return 0, 1
				}
				if err != nil {
					return 0, 2
				}
			}
			blocker, code := e.initialSlotItem(ctx, candidate, n, jobDir, filepath.Join(sessions, entry.Name()), hasJob, explicit)
			if lock != nil {
				if err := lock.Close(); err != nil {
					return 0, 2
				}
			}
			if code != 0 {
				return blocker, code
			}
		}
	}
	return 0, 0
}

func (e Engine) initialSlotItem(ctx context.Context, candidate, item github.Number, job, session string, hasJob, explicit bool) (github.Number, int) {
	if hasJob {
		normal, err := initialExists(filepath.Join(job, journal.NormalCompletionName))
		if err != nil {
			return 0, 2
		}
		_, err = os.Lstat(filepath.Join(job, "initial-abandoned"))
		if err == nil {
			if normal {
				return 0, 2
			}
			abandoned, err := e.InitialAbandonment(ctx, item)
			if err != nil || !abandoned {
				return 0, 2
			}
			if item == candidate {
				return 0, 1
			}
			return 0, 0
		}
		if !errors.Is(err, os.ErrNotExist) {
			return 0, 2
		}
		root, err := os.OpenRoot(job)
		if err != nil {
			return 0, 2
		}
		defer root.Close()
		name := journal.InitialName()
		info, err := root.Lstat(name)
		if err == nil {
			if !info.Mode().IsRegular() || info.Size() > 65536 {
				return 0, 2
			}
			data, err := readInitialFile(filepath.Join(job, name))
			if err != nil || len(data) > 65536 {
				return 0, 2
			}
			record, err := journal.DecodeInitial(string(data))
			if err != nil {
				return 0, 2
			}
			if item == candidate {
				return 0, 0
			}
			if normal {
				if err := e.confirmNormalCompletion(ctx, item, job); err != nil {
					e.Log("%s Issue #%s: normal-session completion unverifiable: %v", e.Repo, item, err)
					return item, 1
				}
				return 0, 0
			}
			if record.State == journal.Complete {
				return 0, 0
			}
			if explicit && record.State == journal.Blocked && record.ClosedPRs == nil && record.Retry == journal.Ordinary && (record.Reason == journal.NoAssociatedPR || record.Reason == journal.PRClosed) && record.Nonce != "" {
				_, err := root.Lstat("initial-start")
				if errors.Is(err, os.ErrNotExist) {
					raw, err := e.Legacy(ctx, "", "issue_snapshot", item.String())
					if err != nil {
						return 0, 2
					}
					var fresh struct {
						Owned          *bool  `json:"owned"`
						HasPR          *bool  `json:"hasPR"`
						Open           *bool  `json:"open"`
						StateReason    string `json:"stateReason"`
						Implementation string `json:"implementation"`
					}
					if json.Unmarshal([]byte(raw), &fresh) != nil || fresh.Owned == nil || fresh.HasPR == nil || fresh.Open == nil {
						return 0, 2
					}
					if !*fresh.Open && fresh.StateReason == "COMPLETED" {
						return item, 1
					}
					if *fresh.Owned && !*fresh.HasPR && (fresh.Implementation == "none" || fresh.Implementation == "closed") {
						return 0, 0
					}
				} else if err != nil {
					return 0, 2
				}
			}
			return item, 1
		}
		if !errors.Is(err, os.ErrNotExist) || normal {
			return 0, 2
		}
	}
	_, receiptErr := os.Lstat(filepath.Join(job, "initial-start"))
	if receiptErr != nil && !errors.Is(receiptErr, os.ErrNotExist) {
		return 0, 2
	}
	info, sessionErr := os.Stat(session)
	if sessionErr != nil && !errors.Is(sessionErr, os.ErrNotExist) {
		return 0, 2
	}
	if receiptErr != nil && (sessionErr != nil || !info.IsDir()) {
		return 0, 0
	}
	raw, err := e.Legacy(ctx, "", "issue_snapshot", item.String())
	if err != nil {
		return 0, 2
	}
	var snap struct {
		Owned          *bool  `json:"owned"`
		Implementation string `json:"implementation"`
	}
	if json.Unmarshal([]byte(raw), &snap) != nil || snap.Owned == nil || snap.Implementation == "" {
		return 0, 2
	}
	if *snap.Owned && snap.Implementation == "complete" {
		return 0, 0
	}
	return item, 1
}

// InitialInventory returns 0 when clear, 1 when an implementation PR exists,
// and 2 when the normalized inventory cannot be established.
func (e Engine) InitialInventory(ctx context.Context) int {
	unavailable := func() int {
		e.Log("%s: Open PR inventory unavailable or incomplete", e.Repo)
		return 2
	}
	raw, err := e.Legacy(ctx, "", "initial-prs")
	if err != nil {
		return unavailable()
	}
	var prs []github.Number
	if json.Unmarshal([]byte(raw), &prs) != nil || prs == nil {
		return unavailable()
	}
	seen := make(map[github.Number]bool, len(prs))
	labels := make([]string, 0, len(prs))
	for _, n := range prs {
		if !n.Valid() || seen[n] {
			return unavailable()
		}
		seen[n] = true
		labels = append(labels, n.String())
	}
	if len(labels) != 0 {
		e.Log("%s: waiting for implementation PR(s) %s", e.Repo, strings.Join(labels, ", "))
		return 1
	}
	return 0
}

// AuthorizeInitial verifies manual eligibility or the exact bidirectional
// parent grant. The caller is responsible for obtaining a fresh snapshot and
// checking hasPR, dependencies and the enable switch under the required locks.
func (e Engine) AuthorizeInitial(ctx context.Context, snapshot string, number, parent github.Number) int {
	if !number.Valid() || (parent != 0 && (!parent.Valid() || parent == number)) {
		return 1
	}
	var issue struct {
		Eligible *bool                 `json:"eligible"`
		Owned    *bool                 `json:"owned"`
		Open     *bool                 `json:"open"`
		Leaf     *bool                 `json:"leaf"`
		ID       string                `json:"issueId"`
		Parent   *github.IssueIdentity `json:"parent"`
	}
	if json.Unmarshal([]byte(snapshot), &issue) != nil {
		return 2
	}
	if parent == 0 {
		if issue.Eligible == nil {
			return 2
		}
		if *issue.Eligible {
			return 0
		}
		return 1
	}
	if issue.Owned == nil || issue.Open == nil || issue.Leaf == nil || issue.ID == "" {
		return 2
	}
	if !*issue.Owned || !*issue.Open || !*issue.Leaf || issue.Parent == nil {
		return 1
	}
	raw, err := e.Legacy(ctx, "", "autopilot-parent", parent.String())
	if err != nil {
		return 2
	}
	var grant github.ParentGrant
	if json.Unmarshal([]byte(raw), &grant) != nil || grant.ID == "" || grant.Children == nil {
		return 2
	}
	if *issue.Parent != (github.IssueIdentity{ID: grant.ID, Number: parent}) {
		return 1
	}
	for _, child := range grant.Children {
		if child == (github.IssueIdentity{ID: issue.ID, Number: number}) {
			return 0
		}
	}
	return 1
}

// possibleInitialReservation is only a read-budget prefilter, not authorization.
func (e Engine) possibleInitialReservation() bool {
	entries, err := os.ReadDir(filepath.Join(e.State, "jobs", e.Repo))
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "issue-") {
			continue
		}
		data, err := readInitialFile(filepath.Join(e.State, "jobs", e.Repo, entry.Name(), journal.InitialName()))
		if err != nil {
			continue
		}
		fields := strings.Fields(string(data))
		if len(fields) >= 2 && (fields[1] == "started" || fields[1] == "done" || fields[1] == "blocked") {
			return true
		}
	}
	return false
}

func (e Engine) initialReservationReady(ctx context.Context, number, parent github.Number) bool {
	if !e.Enabled() || ctx.Err() != nil {
		return false
	}
	if _, code := e.PlanInitial(ctx, number, parent); code != 0 {
		return false
	}
	raw, err := e.Legacy(ctx, "", "issue_dependencies", number.String())
	var deps struct {
		Ready *bool `json:"ready"`
	}
	return err == nil && json.Unmarshal([]byte(raw), &deps) == nil && deps.Ready != nil && *deps.Ready
}

func (e Engine) clearInitialReservation(ctx context.Context, number, parent github.Number) {
	comments, err := e.readTaskComments(ctx, number, false)
	if err != nil {
		return
	}
	existing := pickTaskComment(comments, "initial-reservation", "")
	if existing == nil {
		return
	}
	body := "**自動初回実装: 予約による待機を終了**\n\n確認時点で、リポジトリの初回実装予約はこの Issue の着手を妨げていません。実行開始や完了を示すものではありません。\n\n" + taskStatusMarker("initial-reservation")
	if existing.Body == body {
		return
	}
	if !e.taskOwner(ctx, false) {
		return
	}
	if _, code := e.InitialSlot(ctx, number, number, false, 0); code != 0 {
		return
	}
	if e.InitialInventory(ctx) != 0 || !e.initialReservationReady(ctx, number, parent) {
		return
	}
	if err := e.writeTaskStatus(ctx, number, existing, body, false); err != nil {
		e.Log("%s Issue #%s: reservation status cleanup deferred", e.Repo, number)
	}
}

// publishInitialReservation holds the repo, candidate and blocker locks through the write.
// A failed write consumes the budget, matching the Bash scheduler.
func (e Engine) publishInitialReservation(ctx context.Context, number, parent, blocker github.Number) bool {
	job := filepath.Join(e.State, "jobs", e.Repo, "issue-"+number.String())
	if os.MkdirAll(job, 0700) != nil {
		return false
	}
	lock, err := statedir.TryLock(job, "lock")
	if err != nil {
		return false
	}
	defer lock.Close()
	if !e.initialReservationReady(ctx, number, parent) {
		return false
	}
	comments, err := e.readTaskComments(ctx, number, false)
	if err != nil {
		return false
	}
	existing := pickTaskComment(comments, "initial-reservation", "")
	blockerJob := filepath.Join(e.State, "jobs", e.Repo, "issue-"+blocker.String())
	info, err := os.Stat(blockerJob)
	if err == nil && info.IsDir() {
		other, err := statedir.TryLock(blockerJob, "lock")
		if err != nil {
			return false
		}
		defer other.Close()
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	found, code := e.InitialSlot(ctx, number, number, false, blocker)
	if code != 1 || found != blocker {
		return false
	}
	inventory := e.InitialInventory(ctx)
	if inventory == 2 {
		return false
	}
	body, err := e.initialReservationMessage(ctx, blocker, parent, inventory)
	if err != nil {
		return false
	}
	body += "\n\n" + taskStatusMarker("initial-reservation")
	if existing != nil && existing.Body == body {
		return false
	}
	if !e.taskOwner(ctx, false) || !e.initialReservationReady(ctx, number, parent) {
		return false
	}
	if err := e.writeTaskStatus(ctx, number, existing, body, false); err != nil {
		e.Log("%s Issue #%s: reservation wait notification deferred", e.Repo, number)
	}
	return true
}

func (e Engine) initialReservationMessage(ctx context.Context, blocker, parent github.Number, inventory int) (string, error) {
	raw, err := e.Legacy(ctx, "", "issue_snapshot", blocker.String())
	if err != nil {
		return "", err
	}
	var snap struct {
		Owned          *bool  `json:"owned"`
		Open           *bool  `json:"open"`
		HasPR          *bool  `json:"hasPR"`
		Implementation string `json:"implementation"`
		StateReason    string `json:"stateReason"`
	}
	if json.Unmarshal([]byte(raw), &snap) != nil || snap.Owned == nil || !*snap.Owned {
		return "", errors.New("unverified blocker")
	}
	body := fmt.Sprintf("**自動初回実装: リポジトリの予約待ち**\n\nIssue #%s の初回実装予約を確認しました。\n\n", blocker)
	if snap.Implementation == "open" {
		body += fmt.Sprintf("Issue #%s の実装 PR は Open です。オーナーは関連する作業と PR の進行状況を確認してください。\n", blocker)
	} else if inventory == 0 && snap.Open != nil && !*snap.Open && snap.HasPR != nil && !*snap.HasPR && snap.Implementation == "closed" && e.initialAbandonJournal(blocker) {
		body += "停止記録があり、実装 PR はマージされずに終了しています。\n\n"
		if snap.StateReason != "NOT_PLANNED" {
			body += fmt.Sprintf("作業を放棄するには、オーナーが Issue #%s を「対応しない（Not planned）」で終了し直す必要があります。\n\n", blocker)
		}
		body += fmt.Sprintf("オーナーは関連する作業と PR の終了を確認し、Issue #%s に放棄手順を含む停止通知が表示された後、新しいコメントに `/agent abandon` とだけ書いてください。\n", blocker)
	} else {
		body += fmt.Sprintf("予約を安全に解除できる状態は確認できません。オーナーは Issue #%s の作業と関連 PR の状態を確認してください。\n", blocker)
	}
	if parent != 0 {
		body += fmt.Sprintf("\n着手許可: 親 Issue #%s（autopilot）\n", parent)
	}
	return strings.TrimSuffix(body, "\n"), nil
}

func (e Engine) initialAbandonJournal(number github.Number) bool {
	dir := filepath.Join(e.State, "jobs", e.Repo, "issue-"+number.String())
	data, err := readInitialFile(filepath.Join(dir, journal.InitialName()))
	if err != nil {
		return false
	}
	fields := strings.Fields(string(data))
	if strings.Join(fields, " ")+"\n" != string(data) {
		return false
	}
	record, err := journal.DecodeInitial(string(data))
	if err != nil {
		return false
	}
	if record.Cursor != "0" && strings.HasPrefix(record.Cursor, "0") {
		return false
	}
	if !(record.State == journal.Blocked && record.Reason == journal.PRClosed && record.Nonce != "" || record.State == journal.Done && record.Attempts != 0) {
		return false
	}
	if _, err := os.Lstat(filepath.Join(dir, "initial-completion-pending")); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	receipt := filepath.Join(dir, "initial-start")
	_, err = os.Lstat(receipt)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || record.State != journal.Done {
		return false
	}
	data, err = readInitialFile(receipt)
	return err == nil && string(data) == fmt.Sprintf("%s %d -\n", strings.TrimSuffix(journal.InitialName(), ".event"), record.Attempts)
}
