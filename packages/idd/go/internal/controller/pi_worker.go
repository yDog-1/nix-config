package controller

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"idd/internal/command"
	"idd/internal/github"
	"idd/internal/workerprofile"
)

type piWork struct {
	Kind, Role, Snapshot, Event, Head, Tree, Job string
	Base, BaseHead, LinkedIssue                  string
	Number, ID, Parent                           github.Number
	Attempts                                     int
	InfrastructureFailure, EvidenceReview        bool
}

func (w piWork) task() (key, label string) {
	switch {
	case w.Kind == "issue":
		return "initial", "初回実装"
	case w.Role == "pr":
		return "review", "レビュー"
	default:
		return "repair", "修正"
	}
}

func (w piWork) prompt(repo string) (file, body string) {
	if w.Role == "pr" {
		file = "review.md"
		body = fmt.Sprintf("Review %s PR #%s at HEAD %s against base %s at %s. Linked Issue: %s. Review only this revision.", repo, w.Number, w.Head, w.Base, w.BaseHead, w.LinkedIssue)
		if w.EvidenceReview {
			body += " This is the one independent same-HEAD review prompted by a confirmed synthetic verification receipt. Assess the report and its limited scope independently. Do not emit a merge signal or start verification."
		}
	} else {
		file = "implement.md"
		body = fmt.Sprintf("Work on %s Issue #%s on branch issue-dev/issue-%s; default base is %s at %s.", repo, w.ID, w.ID, w.Base, w.BaseHead)
		if w.Kind == "pr" {
			body += fmt.Sprintf(" Resume work for PR #%s (observed HEAD %s); inspect current trusted feedback, CI failures and mergeability, then address what is actionable now.", w.Number, w.Head)
			if w.InfrastructureFailure {
				body += " A verified GitHub-hosted runner acquisition cancellation is not a source failure. Do not edit source to address that cancellation or request a rerun."
			}
		} else {
			if w.Parent.Valid() {
				body += fmt.Sprintf(" Initial authorization: autopilot parent #%s.", w.Parent)
			}
			body += " Implement the issue and open its linked PR."
		}
	}
	if w.Kind == "pr" {
		body += fmt.Sprintf(" If this work cannot continue without confirmed manual intervention, end with the exact final line PR-STOP %s MANUAL-REQUIRED. Do not use it for pending CI, transient errors, or work limited only by this pass.", w.Head)
	}
	return file, body
}

type workerLog struct {
	mu  sync.Mutex
	tee io.Writer
}

func (l *workerLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tee.Write(p)
}

func (e Engine) attemptLog(job, event string, attempt int) (Engine, *os.File, error) {
	file, err := openWorkerLog(filepath.Join(job, fmt.Sprintf("%s-attempt-%d.log", event, attempt)))
	if err != nil {
		return e, nil, err
	}
	combined := &workerLog{tee: io.MultiWriter(file, e.Stdout)}
	e.Stdout, e.Stderr = combined, combined
	return e, file, nil
}

func openWorkerLog(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
}

type startReceipt struct {
	replace func(string, string) error
	read    func(string, int64) (string, error)
}

type piLaunch uint8

const (
	piNotLaunched piLaunch = iota
	piUnconfirmed
	piAcknowledged
)

type workerProcess string

const (
	processUnknown    workerProcess = "unobserved"
	processNotStarted workerProcess = "not-started"
	processZero       workerProcess = "exited-zero"
	processNonzero    workerProcess = "exited-nonzero"
	processSignaled   workerProcess = "externally-terminated"
)

func parseWorkerProcess(line string) workerProcess {
	if line == "signaled\n" {
		return processSignaled
	}
	if raw, ok := strings.CutPrefix(line, "exited "); ok {
		value := strings.TrimSuffix(raw, "\n")
		if code, err := strconv.ParseUint(value, 10, 8); err == nil && line == fmt.Sprintf("exited %d\n", code) {
			if code == 0 {
				return processZero
			}
			return processNonzero
		}
	}
	return processUnknown
}

func (e Engine) piCommand(w piWork) (workerprofile.Command, error) {
	if e.WorkerProfiles == nil {
		pi, err := exec.LookPath("pi")
		if err != nil {
			return workerprofile.Command{}, err
		}
		pi, err = filepath.Abs(pi)
		return workerprofile.Command{Executable: pi}, err
	}
	var role workerprofile.Role
	switch {
	case w.Kind == "issue" && w.Role == "issue":
		role = workerprofile.Implementation
	case w.Kind == "pr" && w.Role == "issue":
		role = workerprofile.Repair
	case w.Kind == "pr" && w.Role == "pr":
		role = workerprofile.Review
	}
	if profile, ok := e.WorkerProfiles[role]; role != "" && ok {
		return profile, nil
	}
	return workerprofile.Command{}, errors.New("missing managed worker role profile")
}

func (e Engine) piArgv(w piWork, sessions string, profile workerprofile.Command) []string {
	rolePrompt, prompt := w.prompt(e.Repo)
	session := strings.ReplaceAll(e.Repo, "/", "-") + "-" + w.Role + "-" + w.ID.String()
	if w.EvidenceReview {
		session += "-evidence-" + w.Event
	}
	argv := []string{profile.Executable,
		"-p", "--no-approve", "--no-extensions", "--no-mcp", "--no-skills", "--no-prompt-templates", "--no-themes", "--no-context-files",
		"--session-dir", sessions, "--session-id", session, "--name", e.Repo + "/" + w.Role + "#" + w.ID.String(),
		"--append-system-prompt", filepath.Join(e.Prompts, rolePrompt)}
	if profile.Extension != "" {
		argv = append(argv, "--extension", profile.Extension)
	}
	argv = append(argv, profile.Options...)
	return append(argv, "--", prompt)
}

// runPi uses the existing exec handshake and GNU timeout exit protocol. A
// flock descriptor is close-on-exec; only the start notification pipe is
// inherited by the helper, and the helper closes it on exec of Pi.
func (e Engine) runPi(ctx context.Context, w piWork, duration string, prReceipt startReceipt, recordStart func() error) (int, piLaunch) {
	code, launch, _ := e.runPiObserved(ctx, w, duration, prReceipt, recordStart, nil)
	return code, launch
}

// onExec opts a worker into collecting a separate child wait result.
// Neither the receipt nor its absence changes the existing worker exit policy.
func (e Engine) runPiObserved(ctx context.Context, w piWork, duration string, prReceipt startReceipt, recordStart, onExec func() error) (int, piLaunch, workerProcess) {
	if !e.Enabled() {
		return 0, piNotLaunched, processNotStarted
	}
	sessions := filepath.Join(e.State, "sessions", e.Repo, w.Role+"-"+w.ID.String())
	if err := os.MkdirAll(sessions, 0700); err != nil {
		return 1, piNotLaunched, processNotStarted
	}
	profile, err := e.piCommand(w)
	if err != nil {
		return 127, piNotLaunched, processNotStarted
	}
	lastLog, err := openWorkerLog(filepath.Join(w.Job, "last.log"))
	if err != nil {
		return 1, piNotLaunched, processNotStarted
	}
	defer lastLog.Close()
	ackReader, ackWriter, err := os.Pipe()
	if err != nil {
		return 1, piNotLaunched, processNotStarted
	}
	defer ackReader.Close()
	argv := []string{"--kill-after=20s", "--", duration, "python3", filepath.Join(e.Runtime, "start-pi.py")}
	if onExec != nil {
		argv = append(argv, "--report-exit")
	}
	cmd := command.Process(ctx, "timeout", append(argv, e.piArgv(w, sessions, profile)...)...)
	cmd.Dir, cmd.ExtraFiles = w.Tree, []*os.File{ackWriter}
	cmd.Stdout, cmd.Stderr = io.MultiWriter(lastLog, e.Stdout), e.Stderr
	if !e.Enabled() {
		ackWriter.Close()
		return 0, piNotLaunched, processNotStarted
	}
	if err := cmd.Start(); err != nil {
		ackWriter.Close()
		return processExit(err), piNotLaunched, processNotStarted
	}
	ackWriter.Close()
	type observation struct {
		launch  piLaunch
		process workerProcess
	}
	joined := make(chan observation, 1)
	go func() {
		reader := bufio.NewReader(ackReader)
		ack, err := reader.ReadString('\n')
		switch {
		case err == nil && ack == "not-started\n":
			joined <- observation{piNotLaunched, processNotStarted}
		case err == nil && ack == "started\n":
			finished := make(chan struct{})
			result := make(chan workerProcess, 1)
			go func() {
				process := processUnknown
				if onExec != nil {
					if line, err := reader.ReadSlice('\n'); err == nil {
						process = parseWorkerProcess(string(line))
					}
				}
				_, _ = io.Copy(io.Discard, reader)
				result <- process
				close(finished)
			}()
			if onExec != nil && onExec() != nil {
				e.Log("worker diagnostic: could not record exec acknowledgement")
			}
			launch := piUnconfirmed
			if e.observePi(ctx, w, prReceipt, recordStart, finished) {
				launch = piAcknowledged
			}
			if onExec == nil {
				joined <- observation{launch, processUnknown}
			} else {
				joined <- observation{launch, <-result}
			}
		default:
			joined <- observation{piUnconfirmed, processUnknown}
		}
	}()
	code := processExit(cmd.Wait())
	observed := <-joined
	return code, observed.launch, observed.process
}

func processExit(err error) int {
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exit.ExitCode()
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return 127
	}
	return 1
}

func (e Engine) observePi(ctx context.Context, w piWork, receipt startReceipt, recordStart func() error, finished <-chan struct{}) bool {
	task, label := w.task()
	revision, legacy := "-", ""
	confirmed := true
	if w.Kind == "pr" {
		if err := recordStart(); err != nil {
			e.Log("%s PR #%s: Pi start phase not recorded", e.Repo, w.Number)
			confirmed = false
		}
		var err error
		revision, err = statusRevisionFor(w.Snapshot)
		if err != nil {
			return confirmed
		}
	}
	if err := receipt.replace(task+"-start", fmt.Sprintf("%s %d %s\n", w.Event, w.Attempts, revision)); err != nil {
		return confirmed
	}
	if task == "review" {
		legacy = "<!-- issue-dev:review-result:" + w.Head + " -->"
	}
	if raw, err := receipt.read(task+"-stop", 4096); err == nil {
		if first := strings.Fields(raw); len(first) > 0 && matchHex(first[0], 64) {
			legacy = "<!-- issue-dev:pr-stop:" + first[0] + " -->"
		}
	}
	body := fmt.Sprintf("**自動%s: 実行中**\n\n起動確認 (UTC): %s\n\n試行回数: %d", label, time.Now().UTC().Format(time.RFC3339), w.Attempts)
	if w.Kind == "pr" {
		body += "\n\n対象コミット: `" + w.Head + "`"
	}
	// The first delivery describes a successfully acknowledged exec. Only
	// retries are suppressed at EOF so a fast Pi run still has its receipt.
	for delay := 2 * time.Second; ; delay = 15 * time.Second {
		check := func() bool {
			if task == "initial" && !e.initialStillAuthorized(ctx, w.Number, w.Parent, true) {
				return false
			}
			if delay != 2*time.Second {
				select {
				case <-finished:
					return false
				default:
				}
			}
			return true
		}
		if err := e.publishCheckedStatus(ctx, w.Number, task, body, legacy, statusCreate, w.Snapshot, true, check); err == nil {
			return confirmed
		}
		e.Log("%s %s #%s: start notification unconfirmed", e.Repo, w.Kind, w.Number)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return confirmed
		case <-finished:
			timer.Stop()
			return confirmed
		case <-timer.C:
			if !e.Enabled() {
				return confirmed
			}
		}
	}
}

func matchHex(value string, length int) bool {
	return len(value) == length && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f')
	}) < 0
}

func workerDuration() string {
	if value := os.Getenv("ISSUE_DEV_TIMEOUT"); value != "" {
		return value
	}
	return "60m"
}

func repairDuration(seconds int64) string { return strconv.FormatInt(seconds, 10) + "s" }
