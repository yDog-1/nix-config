package project

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"idd/internal/generation"
	"idd/internal/journal"
	"idd/internal/statedir"
)

const nonblock = syscall.O_NONBLOCK

var digestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var stopReasons = map[string]bool{
	"attempt-limit": true, "repair-limit": true, "no-progress": true, "repair-start-budget": true,
	"repair-time-budget": true, "repair-timeout-invalid": true, "repair-state-unknown": true, "unknown-start": true, "manual-required": true,
}

type Local struct {
	State string
	// Keys are case-folded repository names, values are the exact names in the
	// immutable idd allowlist used for job paths and generation claim keys.
	Repos    map[string]string
	claims   generation.Claims
	claimErr bool
	disabled bool
}

func (l *Local) Tracks(c Config) (Tracks, error) {
	t := Tracks{Issues: map[string][]int{}, PRs: map[string][]int{}}
	for _, repo := range c.Repos {
		dir := filepath.Join(l.State, "jobs", l.Repos[strings.ToLower(repo)])
		f, err := os.Open(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return t, errors.New("idd job inventory unavailable")
		}
		entries, err := f.ReadDir(5001)
		f.Close()
		if err != nil && !errors.Is(err, io.EOF) || len(entries) > 5000 {
			return t, errors.New("idd job inventory incomplete")
		}
		for _, entry := range entries {
			kind, key, _ := strings.Cut(entry.Name(), "-")
			n, err := strconv.Atoi(key)
			if err != nil || n < 1 || int64(n) > 2147483647 || strconv.Itoa(n) != key {
				continue
			}
			if kind != "issue" && kind != "investigation" && kind != "pr" {
				continue
			}
			if !entry.IsDir() {
				return t, errors.New("invalid idd job inventory entry")
			}
			if kind == "pr" {
				t.PRs[repo] = append(t.PRs[repo], n)
			} else {
				t.Issues[repo] = append(t.Issues[repo], n)
			}
		}
	}
	return t, nil
}

func (l *Local) Sample() {
	var err error
	l.claims, err = (generation.Deployment{State: l.State}).ObserveClaims()
	l.claimErr = err != nil
	stopped, err := os.Lstat(filepath.Join(l.State, "enabled"))
	l.disabled = errors.Is(err, os.ErrNotExist)
	if !l.disabled && (err != nil || !stopped.Mode().IsRegular()) {
		l.claimErr = true
	}
}

func readReceipt(dir, name string) (string, time.Time, error) {
	root, err := statedir.OpenClaimed(dir)
	if err != nil {
		return "", time.Time{}, err
	}
	defer root.Close()
	path := filepath.Join(dir, name)
	before, err := os.Lstat(path)
	if err != nil {
		return "", time.Time{}, err
	}
	data, err := root.Read(name, 4096)
	if err != nil {
		return "", time.Time{}, err
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		return "", time.Time{}, errors.New("journal changed during observation")
	}
	return data, after.ModTime(), nil
}

func receiptFields(s string) []string {
	line, ok := strings.CutSuffix(s, "\n")
	if !ok || strings.ContainsAny(line, "\r\n") {
		return nil
	}
	return strings.Fields(line)
}

func (l *Local) job(r Ref, kind string) (string, string) {
	repo := l.Repos[strings.ToLower(r.Repository.NameWithOwner)]
	return filepath.Join(l.State, "jobs", repo, fmt.Sprintf("%s-%d", kind, r.Number)), fmt.Sprintf("%s/%s#%d", repo, kind, r.Number)
}

func (l *Local) Issue(i Issue) Evidence {
	if !i.Open || i.Work.State == Blocked {
		return i.Work
	}
	dir, key := l.job(i.Ref, "issue")
	// A journal that exists but cannot be interpreted is never a fresh task.
	raw, _, err := readReceipt(dir, journal.InitialName())
	claim := l.claims.For(key)
	if err == nil {
		rec, err := journal.DecodeInitial(raw)
		if err != nil {
			return Evidence{Unknown, "unrecognized initial job state"}
		}
		switch rec.State {
		case journal.Blocked:
			if len(i.PRs) == 0 || rec.Reason != journal.NoAssociatedPR && rec.Reason != journal.PRClosed {
				return Evidence{Blocked, "initial: " + string(rec.Reason)}
			}
		case journal.Started:
			marker, at, err := readReceipt(dir, "initial-start")
			f := receiptFields(marker)
			if !rec.Exited && !l.claimErr && claim.Live && !at.Before(claim.Since) && err == nil &&
				len(f) == 3 && f[0] == strings.TrimSuffix(journal.InitialName(), ".event") && f[1] == strconv.Itoa(rec.Attempts) && f[2] == "-" {
				return Evidence{Implementing, "verified initial worker"}
			}
			if !rec.Exited && len(i.PRs) == 0 {
				return Evidence{Unknown, "initial attempt has no current verified start"}
			}
		case journal.Done, journal.Complete:
			if len(i.PRs) == 0 {
				return Evidence{Unknown, "initial result not corroborated by GitHub"}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Evidence{Unknown, "initial job record unavailable"}
	}
	if i.QueueApproved {
		abandoned, err := l.abandonment(i.Ref)
		if err != nil {
			return Evidence{Unknown, "idd queue child abandonment state unavailable"}
		}
		if abandoned {
			return Evidence{Blocked, "queue child recorded as abandoned by idd"}
		}
	}
	if l.claimErr {
		return Evidence{Unknown, "idd generation observation unavailable"}
	}
	if claim.Phase == "running" && !claim.Live {
		return Evidence{Unknown, "worker claim has no verified live lock"}
	}
	if claim.Phase != "" {
		return Evidence{Waiting, "idd handoff or reservation; no verified initial start"}
	}
	if len(i.PRs) == 0 {
		if evidence := l.dependencyEvidence(i); evidence.State != "" {
			return evidence
		}
	}
	if i.Investigation && len(i.PRs) == 0 && !i.UnresolvedDependency && !l.disabled {
		// Investigation currently runs status-only preflight; there is no
		// sandboxed investigation worker in this controller generation.
		return Evidence{Blocked, "investigation sandbox unavailable"}
	}
	if l.disabled && (i.Approved || i.QueueApproved || i.Investigation) {
		return Evidence{Waiting, "idd execution disabled"}
	}
	return Evidence{}
}

func (l *Local) Pull(p rawPR, issues []Issue) Evidence {
	if p.State != "OPEN" {
		return Evidence{}
	}
	if !oidPattern.MatchString(p.HeadRefOid) || p.IsDraft == nil {
		return Evidence{Unknown, "PR head or review snapshot unavailable"}
	}
	if l.claimErr {
		return Evidence{Unknown, "idd generation observation unavailable"}
	}
	dir, key := l.job(p.Ref, "pr")
	review := l.claims.For(key)
	if review.Phase == "running" && !review.Live {
		return Evidence{Unknown, "review claim has no verified live lock"}
	}
	// The repair event is stored under the associated Issue, not the PR.
	// Require that exact repository/branch identity, a verified current head
	// and an acknowledged start later than its live generation claim.
	for _, i := range issues {
		if !slices.Contains(i.PRs, p.ID) || !strings.EqualFold(i.Repository.NameWithOwner, p.Repository.NameWithOwner) || p.HeadRefName != fmt.Sprintf("issue-dev/issue-%d", i.Number) {
			continue
		}
		issueDir, issueKey := l.job(i.Ref, "issue")
		claim := l.claims.For(issueKey)
		if claim.Phase == "running" && !claim.Live {
			return Evidence{Unknown, "repair claim has no verified live lock"}
		}
		marker, at, err := readReceipt(dir, "repair-start")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return Evidence{Unknown, "repair start record unavailable"}
		}
		if err == nil {
			f := receiptFields(marker)
			if len(f) != 3 || !digestPattern.MatchString(f[0]) || !digestPattern.MatchString(f[2]) {
				return Evidence{Unknown, "unrecognized repair start record"}
			}
			raw, _, err := readReceipt(issueDir, fmt.Sprintf("repair-%d-%s.event", p.Number, f[0]))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return Evidence{Unknown, "repair attempt record unavailable"}
			}
			event := receiptFields(raw)
			if err == nil && len(event) == 4 && event[0] == f[1] && event[1] == "started" && event[2] == "pi" && event[3] == p.HeadRefOid {
				if claim.Live && !at.Before(claim.Since) {
					return Evidence{Repairing, "verified repair worker"}
				}
				return Evidence{Unknown, "repair attempt has no current verified worker"}
			}
		}
	}
	for _, task := range []string{"repair", "review"} {
		raw, _, err := readReceipt(dir, task+"-stop")
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return Evidence{Unknown, "PR stop record unavailable"}
		}
		f := receiptFields(raw)
		if len(f) != 6 || !digestPattern.MatchString(f[0]) || !oidPattern.MatchString(f[1]) || !stopReasons[f[3]] || (f[5] != "sent" && f[5] != "pending") {
			return Evidence{Unknown, "unrecognized PR stop record"}
		}
		if f[1] == p.HeadRefOid {
			return Evidence{Blocked, task + ": " + f[3]}
		}
	}
	return Evidence{}
}
