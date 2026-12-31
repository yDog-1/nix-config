package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"idd/internal/generation"
	"idd/internal/github"
	"idd/internal/journal"
)

const legacyUsage = "usage: issue-dev inspect-legacy-copy /absolute/export OWNER/REPO ISSUE [PR [REPAIR_EVENT]]"

var (
	legacyEvent         = regexp.MustCompile(`^[a-f0-9]{64}$`)
	legacyHead          = regexp.MustCompile(`^[a-f0-9]{40}$`)
	repairPrepareFailed = regexp.MustCompile(`^([1-3]) started prepare-failed ([a-f0-9]{40})\n$`)
	repairRecord        = regexp.MustCompile(`^[1-3] (?:(?:started|done)|(?:(?:started (?:prepare|pi|result|exited)|done result|blocked pi) [a-f0-9]{40}))\n$`)
	workerExitLine      = regexp.MustCompile(`^issue-dev worker exited with status (?:0|[1-9][0-9]{0,2})$`)
	legacyRepairStart   = regexp.MustCompile(`^([a-f0-9]{64}) ([1-3]) [a-f0-9]{64}\n$`)
	legacyInitialStart  = regexp.MustCompile(`^([a-f0-9]{64}) ([1-3]) -\n$`)
)

type legacyScope struct {
	path, repo                 string
	issue, pr                  github.Number
	event, record, start, logs string
	entries                    map[string]bool
	repair                     bool
}

func parseLegacyScope(args []string) (legacyScope, bool) {
	var s legacyScope
	if len(args) < 3 || len(args) > 5 || !filepath.IsAbs(args[0]) || filepath.Clean(args[0]) != args[0] || args[0] == "/" || !github.ValidRepo(args[1]) || !number(args[2]).Valid() {
		return s, false
	}
	s.path, s.repo, s.issue = args[0], args[1], number(args[2])
	jobs := "jobs/" + s.repo + "/"
	s.logs = jobs + "issue-" + s.issue.String() + "/"
	s.event, s.record, s.start = strings.TrimSuffix(journal.InitialName(), ".event"), s.logs+journal.InitialName(), s.logs+"initial-start"
	s.entries = map[string]bool{"enabled": false, "merge-enabled": false, "herdr.json": true}
	if len(args) >= 4 {
		s.pr = number(args[3])
		if !s.pr.Valid() || s.pr == s.issue {
			return s, false
		}
		s.entries["pr.json"] = true
	}
	if len(args) == 5 {
		s.repair = true
		s.event = args[4]
		if !legacyEvent.MatchString(s.event) {
			return s, false
		}
		s.record = s.logs + "repair-" + s.pr.String() + "-" + s.event + ".event"
		s.start = jobs + "pr-" + s.pr.String() + "/repair-start"
	}
	for _, name := range []string{s.record, s.start, s.log("1"), s.log("2"), s.log("3")} {
		s.entries[name] = true
	}
	return s, true
}

func (s legacyScope) log(attempt string) string {
	return s.logs + s.event + "-attempt-" + attempt + ".log"
}

func inspectLegacyCopy(out, stderr io.Writer, args []string) int {
	return inspectLegacy(out, stderr, args, captureLegacyCopy)
}

func inspectLegacy(out, stderr io.Writer, args []string, capture func(string, map[string]bool) (map[string]evidence, error)) int {
	s, ok := parseLegacyScope(args)
	if !ok {
		fmt.Fprintln(stderr, legacyUsage)
		return 2
	}
	fmt.Fprintln(out, "handoff: blocked (legacy dispatch and pending requests are not proven quiescent)")
	before, err := capture(s.path, s.entries)
	if err != nil {
		fmt.Fprintf(stderr, "evidence unavailable or unsupported: %v\n", err)
		return 1
	}
	after, err := capture(s.path, s.entries)
	if err != nil || !maps.Equal(before, after) {
		fmt.Fprintln(out, "evidence: changed or unreadable during inspection; discard this observation")
		return 1
	}
	if after["generation"].present {
		manifest := after["generation/current"].text
		root, valid := strings.CutPrefix(strings.TrimSuffix(manifest, "\n"), "1 ")
		if after["generation"].stat.Mode&syscall.S_IFMT == syscall.S_IFDIR && valid && strings.HasSuffix(manifest, "\n") && generation.StorePath(root) {
			fmt.Fprintln(out, "deployment: generation marker present; not legacy")
		} else {
			fmt.Fprintln(out, "deployment: incomplete or unsupported generation state; preserve it")
		}
		return 1
	}
	for _, name := range []string{"enabled", "merge-enabled"} {
		if after[name].present {
			fmt.Fprintf(out, "switch: %s present in copy\n", name)
		}
	}
	fmt.Fprintf(out, "herdr: %s\n", inspectHerdr(after["herdr.json"]))
	fmt.Fprintf(out, "target: %s issue#%s\n", s.repo, s.issue)
	if s.repair {
		fmt.Fprintf(out, "repair PR: #%s\n", s.pr)
	}
	fmt.Fprintf(out, "event: %s\n", s.event)
	record := after[s.record]
	if record.present {
		fmt.Fprintf(out, "journal sha256: %x\n", sha256.Sum256([]byte(record.text)))
	}
	fmt.Fprintf(out, "attempt: %s\n", s.inspectAttempt(after))
	if s.pr.Valid() {
		fmt.Fprintf(out, "remote PR #%s: %s\n", s.pr, s.inspectRemote(after["pr.json"]))
	}
	return 0
}

func (s legacyScope) inspectAttempt(values map[string]evidence) string {
	record, start := values[s.record], values[s.start]
	if !record.present {
		return "unobservable (journal missing; no no-start inference)"
	}
	fields := strings.Fields(record.text)
	var marker []string
	switch {
	case s.repair && (repairPrepareFailed.MatchString(record.text) || repairRecord.MatchString(record.text)):
		marker = legacyRepairStart.FindStringSubmatch(start.text)
	case !s.repair:
		if _, err := journal.DecodeInitial(record.text); err != nil {
			return "unsupported initial journal"
		}
		marker = legacyInitialStart.FindStringSubmatch(start.text)
	default:
		return "unsupported repair journal"
	}
	attempt := fields[0]
	prefix := attempt + ": "
	if start.present && marker == nil {
		return prefix + "unknown (malformed start receipt)"
	}
	matchingStart := marker != nil && marker[1] == s.event && marker[2] == attempt
	if s.repair && repairPrepareFailed.MatchString(record.text) {
		if matchingStart {
			return prefix + "contradictory pre-invocation phase and matching Pi start receipt"
		}
		if marker != nil && marker[1] == s.event && marker[2] > attempt {
			return prefix + "contradictory journal count and later Pi start receipt for the same event"
		}
		for later := attempt[0] + 1; later <= '3'; later++ {
			if values[s.log(string(later))].present {
				return prefix + "contradictory journal count and later log for the same event"
			}
		}
		log := values[s.log(attempt)]
		lines := strings.Split(strings.TrimSuffix(log.text, "\n"), "\n")
		header := fmt.Sprintf("issue-dev %s issue#%s event %.12s attempt %s", s.repo, s.issue, s.event, attempt)
		if !log.present || !strings.HasSuffix(log.text, "\n") || len(lines) < 2 || lines[0] != header || !workerExitLine.MatchString(lines[len(lines)-1]) {
			return prefix + "unknown (pre-invocation phase lacks matching complete event log)"
		}
		for _, line := range lines[1 : len(lines)-1] {
			if line == header || workerExitLine.MatchString(line) {
				return prefix + "unknown (ambiguous attempt boundaries in event log)"
			}
		}
		return prefix + "recorded pre-invocation failure (matching repair phase and log; not a drain proof)"
	}
	if matchingStart {
		return prefix + "Pi start receipt recorded; exit not verified by this inspection"
	}
	if marker != nil {
		return prefix + "unknown (start receipt does not identify this attempt)"
	}
	return prefix + "historical outcome unknown to this inspection (no matching start or pre-invocation proof)"
}

// The supported hc listing is a terminal inventory, not a pending-request API.
func inspectHerdr(capture evidence) string {
	const unknown = "unobservable (missing or unsupported terminal inventory); pending requests unknown"
	var data struct{ Terminals []map[string]json.RawMessage }
	if !capture.present || decodeEvidence(capture.text, &data) != nil || data.Terminals == nil {
		return unknown
	}
	for _, terminal := range data.Terminals {
		if len(terminal) == 0 {
			return unknown
		}
	}
	if len(data.Terminals) > 0 {
		return "capture lists terminals (running or queued work possible); scope, exact attempt, and pending requests not verified"
	}
	return "capture lists no terminals; scope, pending requests, and process exits unknown"
}

func (s legacyScope) inspectRemote(capture evidence) string {
	var pr struct {
		Number, LinkedIssue github.Number
		Trusted, Draft      *bool
		Head, State         string
	}
	if !capture.present || decodeEvidence(capture.text, &pr) != nil || pr.Number != s.pr || pr.LinkedIssue != s.issue || pr.Trusted == nil || !*pr.Trusted || pr.Draft == nil || *pr.Draft || !legacyHead.MatchString(pr.Head) || pr.State != "MERGED" {
		return "missing or inconsistent merge in supplied normalized PR capture"
	}
	return "capture reports a trusted merge at head " + pr.Head + "; provenance unchecked; not bound to a worker attempt or exit"
}

// No recognized field may occur twice, including case variants accepted by
// encoding/json. These two capture formats need only top-level fields.
func decodeEvidence(text string, value any) error {
	d := json.NewDecoder(strings.NewReader(text))
	first, err := d.Token()
	if err != nil || first != json.Delim('{') {
		return errors.New("expected an object")
	}
	seen := map[string]bool{}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return err
		}
		name := key.(string)
		if strings.IndexFunc(name, func(r rune) bool { return r > 127 }) >= 0 {
			return errors.New("non-ASCII capture field")
		}
		s := strings.ToLower(name)
		if seen[s] {
			return errors.New("duplicate capture field")
		}
		seen[s] = true
		var raw json.RawMessage
		if err := d.Decode(&raw); err != nil {
			return err
		}
	}
	return json.Unmarshal([]byte(text), value)
}
