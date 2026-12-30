package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"time"

	"idd/internal/command"
	"idd/internal/github"
	"idd/internal/statedir"
)

// AbandonmentPRLocks holds every PR lock until Close. The caller must already
// hold the repository and issue locks and must revalidate remote state while
// these locks are held. It is not safe to copy or use concurrently.
type AbandonmentPRLocks struct {
	locks []*statedir.Locked
}

func (l *AbandonmentPRLocks) Close() error {
	var err error
	for i := len(l.locks) - 1; i >= 0; i-- {
		err = errors.Join(err, l.locks[i].Close())
	}
	l.locks = nil
	return err
}

var abandonmentQueue = regexp.MustCompile(`^[0-9a-f]{64} ([1-9][0-9]{0,9})\n$`)

// LockAbandonmentPRs acquires the review/reconciliation, execution and repair
// queue locks nonblockingly and checks local PR handoffs and journals. An error
// means settlement was not established, including lock contention. No lock is
// retained on failure. Caller must Close the returned handle on success.
// The existing runtime repair-policy.py and python3 are required for the
// cross-issue reservation checks; this function does not query remote state.
func (e *Engine) LockAbandonmentPRs(ctx context.Context, prs []uint64, now time.Time) (_ *AbandonmentPRLocks, err error) {
	if !github.ValidRepo(e.Repo) {
		return nil, errors.New("invalid managed repository")
	}
	numbers := append([]uint64(nil), prs...)
	sort.Slice(numbers, func(i, j int) bool { return numbers[i] < numbers[j] })
	for i, n := range numbers {
		if n == 0 || n > 9999999999 || i > 0 && n == numbers[i-1] {
			return nil, errors.New("invalid or duplicate PR number")
		}
	}
	locks := &AbandonmentPRLocks{}
	defer func() {
		if err != nil {
			err = errors.Join(err, locks.Close())
		}
	}()
	jobs := filepath.Join(e.State, "jobs", e.Repo)
	for _, n := range numbers {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		dir := filepath.Join(jobs, "pr-"+strconv.FormatUint(n, 10))
		if err = os.MkdirAll(dir, 0777); err != nil {
			return nil, err
		}
		var current *statedir.Locked
		for _, name := range []string{"reconcile.lock", "lock", "repair-queue.lock"} {
			current, err = statedir.TryLock(dir, name)
			if err != nil {
				return nil, fmt.Errorf("PR %d %s: %w", n, name, err)
			}
			locks.locks = append(locks.locks, current)
		}
		for _, name := range []string{"review-start", "repair-start", "review-result.pending"} {
			var exists bool
			exists, err = current.Exists(name)
			if err != nil {
				return nil, err
			}
			if exists {
				return nil, fmt.Errorf("PR %d has unsettled %s", n, name)
			}
		}
		var exists bool
		exists, err = current.Exists("repair-queued")
		if err != nil {
			return nil, err
		}
		if exists {
			var raw string
			raw, err = current.Read("repair-queued", 128)
			if err != nil {
				return nil, err
			}
			match := abandonmentQueue.FindStringSubmatch(raw)
			if match == nil {
				return nil, fmt.Errorf("PR %d has invalid repair handoff", n)
			}
			at, parseErr := strconv.ParseInt(match[1], 10, 64)
			if parseErr != nil || now.Unix() <= at || now.Unix()-at <= 300 {
				return nil, fmt.Errorf("PR %d has recent repair handoff", n)
			}
		}
		checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, runErr := command.Run(checkCtx, "python3", "-c", abandonmentJournalCheck,
			filepath.Join(e.Runtime, "repair-policy.py"), jobs, strconv.FormatUint(n, 10))
		cancel()
		if runErr != nil {
			return nil, fmt.Errorf("PR %d journal settlement: %w", n, runErr)
		}
	}
	return locks, nil
}

// Keep reservation accounting in the authoritative repair policy rather than
// maintaining a second, subtly different implementation of that protocol.
const abandonmentJournalCheck = `
from pathlib import Path
import runpy
import sys

policy_file, jobs_path, pr = sys.argv[1:]
jobs = Path(jobs_path)
policy = runpy.run_path(policy_file)
try:
    for path in (jobs / f"pr-{pr}").glob("*.event"):
        lines = path.read_text().splitlines()
        fields = lines[0].split() if len(lines) == 1 else []
        if not policy["HASH"].fullmatch(path.stem) or not fields or fields[0] not in {"1", "2", "3"}:
            sys.exit(1)
        if fields[1:] == ["done"]:
            continue
        if len(fields) != 4 or tuple(fields[1:3]) not in {("done", "result"), ("blocked", "pi")} or not policy["OID"].fullmatch(fields[3]):
            sys.exit(1)
    for job in jobs.glob("issue-*"):
        events, passes = policy["journals"](job, pr)
        admitted = {record["event"] for record in passes}
        if any(status == "started" and (phase not in policy["RETRYABLE_PHASES"] or event not in admitted)
               for event, (_, status, phase, _) in events.items()):
            sys.exit(1)
        if passes and policy["decide"](job, pr, "", {"head": passes[-1]["head"]}, 0, passes[-1]["at"], "60m")["reason"] == "unknown-start":
            sys.exit(1)
except (KeyError, OSError, TypeError, ValueError):
    sys.exit(1)
`
