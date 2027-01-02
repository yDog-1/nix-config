package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"idd/internal/github"
	"idd/internal/statedir"
)

var prHex40 = regexp.MustCompile(`^[a-f0-9]{40}$`)
var prHex64 = regexp.MustCompile(`^[a-f0-9]{64}$`)
var prNumber = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)
var prCount = regexp.MustCompile(`^[0-9]{1,9}$`)

func prDigest(s string) string { d := sha256.Sum256([]byte(s)); return hex.EncodeToString(d[:]) }

type prSnapshot struct {
	Number  github.Number   `json:"number"`
	Trusted *bool           `json:"trusted"`
	State   string          `json:"state"`
	Head    string          `json:"head"`
	HeadRef string          `json:"headRef"`
	Issue   json.RawMessage `json:"issue"`
	Repair  json.RawMessage `json:"repair"`
	Review  json.RawMessage `json:"review"`
}

func prValue(v json.RawMessage) string {
	if len(v) == 0 || string(v) == "null" || string(v) == "false" {
		return ""
	}
	var s string
	if json.Unmarshal(v, &s) == nil {
		return s
	}
	return string(v)
}
func prRead(path string) ([]string, error) {
	b, err := readInitialFile(path)
	if err != nil {
		return nil, err
	}
	i := bytes.IndexByte(b, '\n')
	if i != len(b)-1 || i < 0 {
		return nil, errors.New("expected one terminated record")
	}
	return strings.Fields(string(b[:i])), nil
}
func prExists(path string) bool { st, err := os.Stat(path); return err == nil && st.Mode().IsRegular() }
func prRemove(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
func prWrite(lock *statedir.Locked, name, value string) error { return lock.Replace(name, value+"\n") }

type prStop struct{ key, head, phase, reason, count, delivery string }

func (s prStop) value() string {
	return strings.Join([]string{s.key, s.head, s.phase, s.reason, s.count}, " ")
}
func prParseStop(f []string) (prStop, error) {
	if len(f) != 6 || !prHex64.MatchString(f[0]) || (f[5] != "sent" && f[5] != "pending") {
		return prStop{}, errors.New("invalid stop receipt")
	}
	return prStop{f[0], f[1], f[2], f[3], f[4], f[5]}, nil
}
func prMessage(task string, s prStop, status string) (string, error) {
	labels := map[string]string{"repair": "修正", "review": "レビュー"}
	stages := map[string]string{"dispatch": "修正の起動判定", "prepare": "Pi起動前の準備（Pi未起動）", "prepare-failed": "Pi起動前の準備（Pi未起動）", "exited": "試行の終了を確認", "pi": "Piの起動・実行", "result": "Pi終了後の結果処理", "unknown": "不明（旧形式の記録）"}
	reasons := map[string]string{"attempt-limit": "同じイベントの試行上限に達しました。", "repair-limit": "旧版でこのPRの修正試行の合計上限に達しました。", "no-progress": "確認できる進展がないまま修正を繰り返しました。", "repair-start-budget": "このPRの修正試行の安全上限に達しました。", "repair-time-budget": "このPRの自動修正期間の安全上限に達しました。", "repair-timeout-invalid": "修正のタイムアウト設定を安全な値として確認できません。", "repair-state-unknown": "修正履歴または予算の消費量を確認できません。", "unknown-start": "過去の修正が確実に終了したことを確認できません。", "manual-required": "自動処理を続けるには手動対応が必要です。"}
	label, ok := labels[task]
	if !ok {
		return "", errors.New("invalid task")
	}
	stage, ok := stages[s.phase]
	if !ok {
		return "", errors.New("invalid phase")
	}
	desc, ok := reasons[s.reason]
	if !ok || !prHex40.MatchString(s.head) || !prCount.MatchString(s.count) {
		return "", errors.New("invalid stop")
	}
	next := "最新のPR状態を確認してください。"
	title := "停止解除または対象変更を確認"
	if status == "active" {
		title = "停止"
		next = "GitHubで対象の状態を確認し、必要な対応を手動で行ってください。"
		if s.reason == "no-progress" {
			next = "現在のHEADで失敗したCIと未解決のレビュー指摘を確認し、必要な修正を手動で行ってください。"
		}
		if s.reason == "repair-limit" {
			next += " オーナーがこのPRだけの再開を許可する場合、この通知より後に新しいコメントの先頭行に `/agent retry-repair <HEAD>` と書いてください。`<HEAD>` は現在の完全なコミットSHAに置き換えてください。"
		}
	} else if status != "released" {
		return "", errors.New("invalid status")
	}
	return fmt.Sprintf("**自動%s: %s**\n\n工程: %s\n\n理由: `%s` — %s\n\n試行回数: %s\n\n対象コミット: `%s`\n\n次の対応: %s", label, title, stage, s.reason, desc, s.count, s.head, next), nil
}

type prReconciler struct {
	e              *Engine
	ctx            context.Context
	number         github.Number
	snapRaw        string
	snap           prSnapshot
	job            string
	lock           *statedir.Locked
	repairAttempts []repairAttempt
}

func (r *prReconciler) publish(task, body, legacy, mode string) error {
	var m statusMode
	switch mode {
	case "create":
		m = statusCreate
	case "existing":
		m = statusExisting
	case "running-only":
		m = statusRunningOnly
	default:
		return errors.New("invalid status mode")
	}
	return r.e.publishStatus(r.ctx, r.number, task, body, legacy, m, r.snapRaw, false)
}
func (r *prReconciler) current(task, signal, issue string) (*prStop, error) {
	if task == "repair" {
		if !prNumber.MatchString(issue) {
			return nil, nil
		}
		n, err := strconv.ParseInt(issue, 10, 64)
		if err != nil {
			return nil, err
		}
		raw, err := r.e.prRepairPolicy(r.ctx, r.snapRaw, r.number, signal, github.Number(n))
		if err != nil {
			return nil, err
		}
		var p struct {
			Reason   string          `json:"reason"`
			Phase    string          `json:"phase"`
			Count    json.Number     `json:"count"`
			Timeline json.RawMessage `json:"timeline"`
		}
		if err = json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, err
		}
		if p.Reason == "admit" || p.Reason == "idle" {
			return nil, nil
		}
		if p.Reason == "" || p.Phase == "" || p.Count == "" {
			return nil, errors.New("invalid repair plan")
		}
		r.repairAttempts = nil
		if json.Unmarshal(p.Timeline, &r.repairAttempts) != nil {
			r.repairAttempts = nil
		}
		return &prStop{key: prDigest(r.e.Repo + ":" + r.number.String() + ":" + issue + ":repair:" + p.Reason), head: r.snap.Head, phase: p.Phase, reason: p.Reason, count: p.Count.String()}, nil
	}
	if !prHex64.MatchString(signal) {
		return nil, nil
	}
	event := prDigest("review:" + signal)
	if b, err := os.ReadFile(filepath.Join(r.job, "review-result.pending")); err == nil {
		var v struct {
			Event string `json:"event"`
			Head  string `json:"head"`
		}
		if json.Unmarshal(b, &v) == nil && v.Event == event && v.Head == r.snap.Head {
			return nil, nil
		}
	}
	// This lane can exhaust its pre-launch budget without a review-start
	// notification. Only report it for the current, confirmed parent receipt.
	if headRE.MatchString(r.snap.Head) {
		if attempts, available := evidenceAttempts(r.job, r.snap.Head); !available && attempts == evidenceAttemptLimit {
			var s prIntakeSnapshot
			if json.Unmarshal([]byte(r.snapRaw), &s) == nil && s.Number == r.number && r.e.confirmedReviewEvidence(s, r.job, event) {
				key := prDigest(r.e.Repo + ":" + r.number.String() + ":evidence-review:" + s.Head + ":" + event + ":attempt-limit")
				return &prStop{key: key, head: s.Head, phase: "prepare", reason: "attempt-limit", count: strconv.Itoa(attempts)}, nil
			}
		}
	}
	f, err := prRead(filepath.Join(r.job, event+".event"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(f) < 3 || len(f[0]) != 1 || f[0] < "1" || f[0] > "3" {
		return nil, errors.New("invalid review journal")
	}
	head := ""
	if len(f) > 3 {
		head = f[3]
	}
	if head != "" && head != r.snap.Head {
		return nil, errors.New("journal head mismatch")
	}
	reason := ""
	phase := f[2]
	if f[1] == "blocked" && phase == "pi" {
		reason = "manual-required"
	} else if f[1] == "started" && f[0] == "3" {
		reason = "attempt-limit"
		if phase != "prepare" && phase != "pi" && phase != "result" {
			phase = "unknown"
		}
	} else {
		return nil, nil
	}
	return &prStop{key: prDigest(r.e.Repo + ":" + r.number.String() + ":" + task + ":" + r.snap.Head + ":" + event + ":" + reason), head: r.snap.Head, phase: phase, reason: reason, count: f[0]}, nil
}
func (r *prReconciler) stop(task, signal, issue string) error {
	current, err := r.current(task, signal, issue)
	if err != nil {
		return err
	}
	name := task + "-stop"
	file := filepath.Join(r.job, name)
	adopt := filepath.Join(r.job, "repair-stop-adopt")
	start := filepath.Join(r.job, task+"-start")
	refresh := false
	f, err := prRead(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		old, err := prParseStop(f)
		if err != nil {
			return err
		}
		same := current != nil && current.key == old.key
		if task == "repair" {
			if current != nil && !same && !prExists(adopt) {
				if err = prWrite(r.lock, "repair-stop-adopt", old.key); err != nil {
					return err
				}
			}
			if !same && !prExists(filepath.Join(r.job, "repair-stop-"+old.key)) {
				if err = prWrite(r.lock, "repair-stop-"+old.key, old.value()+" "+old.delivery); err != nil {
					return err
				}
			}
			if current == nil {
				if !prExists(start) {
					return nil
				}
				return errors.Join(prRemove(file), prRemove(adopt))
			}
		} else if !same {
			marker := "<!-- issue-dev:pr-stop:" + old.key + " -->"
			if r.snap.Head == old.head && signal == "" {
				if !prExists(start) {
					return nil
				}
				body, err := prMessage(task, prStop{head: r.snap.Head, phase: old.phase, reason: old.reason, count: old.count}, "active")
				if err != nil {
					return err
				}
				if err = r.publish(task, body+"\n\n"+marker, marker, "existing"); err != nil {
					return err
				}
				return prRemove(start)
			}
			if !prExists(start) {
				if err = r.publish(task, "**自動レビュー: 停止解除または対象変更を確認**", marker, "existing"); err != nil {
					return err
				}
			}
			if err = prRemove(file); err != nil {
				return err
			}
		}
		if same && old.delivery == "sent" && !prExists(start) {
			// Refresh the no-progress timeline against the new HEAD. Do not
			// refresh legacy retry notices: their timestamp gates owner retries.
			refresh = task == "repair" && current.reason == "no-progress" && current.head != old.head
			if !refresh && (task == "repair" || current.value() == old.value()) {
				return nil
			}
		}
	}
	if current == nil {
		return nil
	}
	body, err := prMessage(task, *current, "active")
	if err != nil {
		return err
	}
	if task == "repair" {
		var s repairObservation
		if json.Unmarshal([]byte(r.snapRaw), &s) == nil {
			target := s.target(r.number, s.Issue)
			body += repairTimeline(r.lock, s.Issue, target, s.Head, r.repairAttempts)
			if current.reason == "no-progress" && len(r.repairAttempts) != 0 {
				r.recordRepairStop(target, *current)
			}
		}
	}
	marker := "<!-- issue-dev:pr-stop:" + current.key + " -->"
	legacy := marker
	if task == "repair" && prExists(adopt) {
		b, err := os.ReadFile(adopt)
		if err != nil {
			return err
		}
		key := strings.TrimRight(string(b), "\n")
		if !prHex64.MatchString(key) {
			return errors.New("invalid adoption receipt")
		}
		legacy = "<!-- issue-dev:pr-stop:" + key + " -->"
	}
	mode := "existing"
	if !refresh {
		mode = "create"
		if err = prWrite(r.lock, name, current.value()+" pending"); err != nil {
			return err
		}
	}
	// On a failed refresh leave the old sent receipt intact so the next
	// reconciliation retries the edit, never a new comment.
	if err = r.publish(task, body+"\n\n"+marker, legacy, mode); err != nil {
		return err
	}
	if err = prWrite(r.lock, name, current.value()+" sent"); err != nil {
		return err
	}
	if task == "repair" {
		if err = prRemove(adopt); err != nil {
			return err
		}
	}
	return prRemove(start)
}

func (r *prReconciler) status(task string) error {
	file := filepath.Join(r.job, task+"-start")
	f, err := prRead(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(f) != 3 || !prHex64.MatchString(f[0]) || len(f[1]) != 1 || f[1] < "1" || f[1] > "3" || !prHex64.MatchString(f[2]) {
		return errors.New("invalid start receipt")
	}
	if r.snap.State == "CLOSED" && strings.HasPrefix(r.snap.HeadRef, "issue-dev/issue-") {
		n := strings.TrimPrefix(r.snap.HeadRef, "issue-dev/issue-")
		if prNumber.MatchString(n) {
			_, err := os.Lstat(filepath.Join(r.e.State, "jobs", r.e.Repo, "issue-"+n, prDigest("initial")+".event"))
			if err == nil {
				return nil
			}
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	label := "レビュー"
	if task == "repair" {
		label = "修正"
	}
	if !*r.snap.Trusted {
		if err = r.publish(task, "**自動"+label+": 管理対象外になったため追跡終了**", "", "running-only"); err != nil {
			return err
		}
		return prRemove(file)
	}
	revision, err := statusRevisionFor(r.snapRaw)
	if err != nil {
		return err
	}
	body := ""
	if revision != f[2] || r.snap.State != "OPEN" {
		body = "**自動" + label + ": 対象変更またはPR終了を確認**"
		if err = r.publish(task, body, "", "existing"); err != nil {
			return err
		}
	} else {
		if prExists(filepath.Join(r.job, task+"-stop")) {
			return nil
		}
		record := filepath.Join(r.job, f[0]+".event")
		if task == "review" {
			if prExists(filepath.Join(r.job, "review-result.pending")) {
				return nil
			}
		} else {
			issue := prValue(r.snap.Issue)
			if !prNumber.MatchString(issue) {
				return nil
			}
			record = filepath.Join(r.e.State, "jobs", r.e.Repo, "issue-"+issue, "repair-"+r.number.String()+"-"+f[0]+".event")
		}
		j, err := prRead(record)
		if err != nil {
			return err
		}
		if len(j) < 4 || len(j[0]) != 1 || j[0] < "1" || j[0] > "3" || j[3] != r.snap.Head {
			return errors.New("invalid execution journal")
		}
		count := j[0]
		switch j[1] {
		case "done":
			body = "**自動" + label + ": 完了**"
			if task == "repair" {
				body = "**自動修正: 試行終了**"
			}
		case "started":
			body = "**自動" + label + ": 停止（実行終了、結果未確認）**"
			count = f[1]
		case "blocked":
			body, err = prMessage(task, prStop{head: r.snap.Head, phase: "pi", reason: "manual-required", count: count}, "active")
			if err != nil {
				return err
			}
		default:
			return errors.New("invalid execution result")
		}
		if j[1] != "blocked" {
			body += "\n\n試行回数: " + count + "\n\n対象コミット: `" + r.snap.Head + "`"
		}
		if err = r.publish(task, body, "", "create"); err != nil {
			return err
		}
	}
	return prRemove(file)
}

func (e *Engine) ReconcilePRStops(ctx context.Context, number github.Number) error {
	return e.reconcilePRStops(ctx, number, "")
}

func (e *Engine) reconcilePRStops(ctx context.Context, number github.Number, raw string) error {
	if !e.Enabled() {
		return nil
	}
	if !github.ValidRepo(e.Repo) || !number.Valid() {
		return errors.New("invalid repository or PR number")
	}
	job := filepath.Join(e.State, "jobs", e.Repo, "pr-"+number.String())
	var snap prSnapshot
	info, err := os.Stat(job)
	if errors.Is(err, os.ErrNotExist) {
		if raw == "" {
			return nil
		}
		if err = json.Unmarshal([]byte(raw), &snap); err != nil {
			return err
		}
		if snap.Trusted == nil || !*snap.Trusted || snap.State != "OPEN" || prValue(snap.Issue) == "" || prValue(snap.Repair) == "" {
			return nil
		}
		if err = os.MkdirAll(job, 0700); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if !info.IsDir() {
		return errors.New("PR job is not a directory")
	}
	lock, err := statedir.TryLock(job, "reconcile.lock")
	if errors.Is(err, statedir.ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	if raw == "" {
		raw, err = e.Legacy(ctx, "", "pr_snapshot", number.String())
		if err != nil {
			return err
		}
	}
	snap = prSnapshot{}
	if err = json.Unmarshal([]byte(raw), &snap); err != nil {
		return err
	}
	if snap.Number != number || snap.Trusted == nil || !prHex40.MatchString(snap.Head) {
		return errors.New("invalid PR snapshot")
	}
	r := prReconciler{e: e, ctx: ctx, number: number, snapRaw: raw, snap: snap, job: job, lock: lock}
	var errs []error
	for _, task := range []string{"repair", "review"} {
		if *snap.Trusted && snap.State == "OPEN" {
			signal := prValue(snap.Repair)
			if task == "review" {
				signal = prValue(snap.Review)
			}
			if err = r.stop(task, signal, prValue(snap.Issue)); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if err = r.status(task); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
func (e *Engine) ReconcilePRReceipts(ctx context.Context) error {
	if !e.Enabled() {
		return nil
	}
	if !github.ValidRepo(e.Repo) {
		return errors.New("invalid repository")
	}
	dir := filepath.Join(e.State, "jobs", e.Repo)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "pr-") {
			continue
		}
		n := strings.TrimPrefix(name, "pr-")
		if !prNumber.MatchString(n) {
			continue
		}
		path := filepath.Join(dir, name)
		if !prExists(filepath.Join(path, "repair-start")) && !prExists(filepath.Join(path, "review-start")) {
			continue
		}
		v, err := strconv.ParseInt(n, 10, 64)
		if err != nil {
			continue
		}
		if err = e.ReconcilePRStops(ctx, github.Number(v)); err != nil {
			errs = append(errs, fmt.Errorf("PR %s: %w", n, err))
		}
	}
	return errors.Join(errs...)
}
