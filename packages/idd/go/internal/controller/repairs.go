package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"idd/internal/github"
	"idd/internal/statedir"
)

// ErrRepairChanged means the admission is stale and must be replanned, rather
// than treated as an execution failure.
var ErrRepairChanged = errors.New("repair admission changed")

var errRepairReservationUnknown = errors.New("repair reservation outcome unknown")

type RepairReservation struct {
	Index   int
	Timeout int64
	At      int64
}

type repairDecision struct {
	Reason      string `json:"reason"`
	Timeout     int64  `json:"timeout"`
	Reservation struct {
		Index      int             `json:"index"`
		Event      string          `json:"event"`
		Attempt    int             `json:"attempt"`
		At         int64           `json:"at"`
		OwnerRetry json.RawMessage `json:"ownerRetry"`
	} `json:"reservation"`
	OwnerAuthorization json.RawMessage `json:"ownerAuthorization"`
}

func decodeRepair(raw string) (repairDecision, error) {
	var d repairDecision
	err := json.Unmarshal([]byte(raw), &d)
	return d, err
}

func repairJSONEqual(a, b json.RawMessage) bool {
	if len(a) == 0 {
		a = []byte("null")
	}
	if len(b) == 0 {
		b = []byte("null")
	}
	var x, y any
	decode := func(raw json.RawMessage, value *any) error {
		decoder := json.NewDecoder(strings.NewReader(string(raw)))
		decoder.UseNumber()
		return decoder.Decode(value)
	}
	if !json.Valid(a) || !json.Valid(b) || decode(a, &x) != nil || decode(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

func (e *Engine) RepairPlan(ctx context.Context, p PRPlan, signal string, issue github.Number) (string, error) {
	key := ""
	if signal != "" {
		sum := sha256.Sum256([]byte("pr:" + p.Number.String() + ":repair:" + signal))
		key = hex.EncodeToString(sum[:])
	}
	job := filepath.Join(e.State, "jobs", e.Repo, "issue-"+issue.String())
	timeout, configured := os.LookupEnv("ISSUE_DEV_TIMEOUT")
	if !configured {
		timeout = "60m"
	}
	policy := func(owner string) (string, error) {
		return e.Legacy(ctx, p.Snapshot, "repair-policy", job, p.Number.String(), key, owner, timeout)
	}
	raw, err := policy("0")
	if err != nil {
		return "", err
	}
	d, err := decodeRepair(raw)
	if err != nil {
		return "", err
	}
	var snapshot struct {
		IssueState string `json:"issueState"`
		Head       string `json:"head"`
	}
	if err := json.Unmarshal([]byte(p.Snapshot), &snapshot); err != nil {
		return "", err
	}
	if signal == "" || d.Reason != "repair-limit" || snapshot.IssueState != "OPEN" {
		return raw, nil
	}
	if !repairHead.MatchString(snapshot.Head) {
		return "", errors.New("invalid repair head")
	}
	authorization, err := e.Legacy(ctx, p.Snapshot, "repair-owner-retry", p.Number.String(), snapshot.Head)
	if err != nil {
		return raw, nil
	}
	var auth struct {
		ID json.Number `json:"id"`
	}
	if err := json.Unmarshal([]byte(authorization), &auth); err != nil {
		return "", err
	}
	owner := auth.ID.String()
	if !repairPositive.MatchString(owner) {
		return "", errors.New("invalid repair owner")
	}
	raw, err = policy(owner)
	if err != nil {
		return "", err
	}
	var obj map[string]json.RawMessage
	if err = json.Unmarshal([]byte(raw), &obj); err != nil {
		return "", err
	}
	d, err = decodeRepair(raw)
	if err != nil {
		return "", err
	}
	if repairJSONEqual(d.Reservation.OwnerRetry, json.RawMessage(owner)) {
		if !json.Valid([]byte(authorization)) {
			return "", errors.New("invalid owner authorization")
		}
		obj["ownerAuthorization"] = json.RawMessage(authorization)
		encoded, err := json.Marshal(obj)
		return string(encoded), err
	}
	return raw, nil
}

var (
	repairHead      = regexp.MustCompile(`^[a-f0-9]{40}$`)
	repairHash      = regexp.MustCompile(`^[a-f0-9]{64}$`)
	repairPositive  = regexp.MustCompile(`^[1-9][0-9]*$`)
	repairTimestamp = regexp.MustCompile(`^[1-9][0-9]{0,10}$`)
)

func (e *Engine) ReserveRepair(ctx context.Context, p PRPlan, signal string, preflightFailed bool) (RepairReservation, error) {
	var result RepairReservation
	if !e.Enabled() {
		return result, errors.New("controller disabled")
	}
	raw, err := e.RepairPlan(ctx, p, signal, p.ID)
	if err != nil {
		return result, err
	}
	d, err := decodeRepair(raw)
	if err != nil {
		return result, err
	}
	generation, err := strconv.Atoi(p.RepairGeneration)
	if err != nil || d.Reason != "admit" || d.Reservation.Event != p.Event || d.Reservation.Attempt != p.Attempts+1 || d.Reservation.Index != generation || !repairJSONEqual(d.OwnerAuthorization, json.RawMessage(p.RepairOwner)) {
		return result, ErrRepairChanged
	}
	fresh, err := e.Legacy(ctx, "", "pr_snapshot", p.Number.String())
	if err != nil {
		return result, err
	}
	if strings.TrimRight(fresh, "\n") != strings.TrimRight(p.Snapshot, "\n") {
		return result, ErrRepairChanged
	}
	var snap struct {
		Head string `json:"head"`
	}
	if err := json.Unmarshal([]byte(fresh), &snap); err != nil {
		return result, err
	}
	if p.RepairOwner != "" {
		owner, err := e.Legacy(ctx, fresh, "repair-owner-retry", p.Number.String(), snap.Head)
		if err != nil || !repairJSONEqual(json.RawMessage(owner), json.RawMessage(p.RepairOwner)) {
			return result, ErrRepairChanged
		}
	}
	if !e.Enabled() {
		return result, ErrRepairChanged
	}
	if d.Timeout <= 0 || d.Reservation.At <= 0 {
		return result, errors.New("invalid repair reservation timing")
	}
	result = RepairReservation{Index: d.Reservation.Index, Timeout: d.Timeout, At: d.Reservation.At}
	if result.At <= 0 {
		return RepairReservation{}, errors.New("invalid repair reservation timestamp")
	}
	if p.RepairOwner != "" && !preflightFailed {
		if _, err := RemainingRepairTime(result); err != nil {
			return RepairReservation{}, ErrRepairChanged
		}
	}
	var plan map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		return RepairReservation{}, err
	}
	var reservation map[string]json.RawMessage
	if err := json.Unmarshal(plan["reservation"], &reservation); err != nil {
		return RepairReservation{}, err
	}
	if preflightFailed {
		reservation["ownerRetry"] = json.RawMessage("null")
	}
	input, err := json.Marshal(reservation)
	if err != nil {
		return RepairReservation{}, err
	}
	_, err = e.Legacy(ctx, string(input), "repair-policy", "reserve", p.Job, p.Number.String())
	if err != nil {
		return RepairReservation{}, fmt.Errorf("%w: %w", errRepairReservationUnknown, err)
	}
	return result, nil
}

func RemainingRepairTime(res RepairReservation) (time.Duration, error) {
	now := time.Now().Unix()
	if res.Timeout <= 0 || res.At <= 0 || now < res.At || now-res.At >= res.Timeout {
		return 0, errors.New("repair time exhausted")
	}
	remaining := res.Timeout - (now - res.At)
	if remaining > int64((time.Duration(1<<63-1))/time.Second) {
		return 0, errors.New("repair timeout overflow")
	}
	return time.Duration(remaining) * time.Second, nil
}

func (e *Engine) QueueRepairWorker(ctx context.Context, p PRPlan) error {
	prJob := filepath.Join(e.State, "jobs", e.Repo, "pr-"+p.Number.String())
	if err := os.MkdirAll(prJob, 0700); err != nil {
		return err
	}
	lock, err := statedir.TryLock(prJob, "repair-queue.lock")
	if errors.Is(err, statedir.ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() {
		if lock != nil {
			lock.Close()
		}
	}()
	jobLock, err := statedir.TryLock(p.Job, "lock")
	if errors.Is(err, statedir.ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := jobLock.Close(); err != nil {
		return err
	}
	now := time.Now().Unix()
	const queuedName = "repair-queued"
	data, err := lock.Read(queuedName, 128)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		fields := strings.Fields(data)
		if len(fields) != 2 || !repairHash.MatchString(fields[0]) || !repairTimestamp.MatchString(fields[1]) {
			return errors.New("invalid queued repair")
		}
		at, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return err
		}
		if fields[0] == p.Dispatch && now-at < 300 {
			return nil
		}
	}
	if !e.Enabled() {
		return nil
	}
	if err := lock.Replace(queuedName, fmt.Sprintf("%s %d\n", p.Dispatch, now)); err != nil {
		return err
	}
	err = lock.Close()
	lock = nil
	if err != nil {
		return err
	}
	return e.LaunchWorker(ctx, "pr", p.Number, p.Role, p.ID, p.Dispatch, 0)
}
