package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"idd/internal/github"
)

type PRPlan struct {
	Number, ID                                                                          github.Number
	Job, Event, Record, Dispatch, Role, Snapshot, Repair, RepairGeneration, RepairOwner string
	Attempts                                                                            int
	DeliveryOnly, EvidenceReview                                                        bool
}

type prIntakeSnapshot struct {
	Number                       github.Number       `json:"number"`
	Issue                        github.Number       `json:"issue"`
	LinkedIssue                  github.Number       `json:"linkedIssue"`
	Draft                        *bool               `json:"draft"`
	ReviewChecks                 []evidenceCheck     `json:"reviewChecks"`
	OrdinaryCI                   *ordinaryCheckState `json:"ordinaryCI"`
	Trusted                      bool                `json:"trusted"`
	State                        string              `json:"state"`
	Head, HeadRef, Base, BaseOid string
	Repair, Review               *string
	MergeReady                   bool `json:"mergeReady"`
}

// prRepairPolicy is the narrow integration seam for the repair-policy peer.
// The adapter must implement repair_plan with snapshot on stdin and PR, signal,
// and issue as positional arguments, and return the full policy JSON.
func (e Engine) prRepairPolicy(ctx context.Context, snapshot string, number github.Number, signal string, issue github.Number) (string, error) {
	return e.RepairPlan(ctx, PRPlan{Number: number, Snapshot: snapshot}, signal, issue)
}

func (e Engine) PlanPR(ctx context.Context, number github.Number, candidate string) (PRPlan, int) {
	if !number.Valid() || !github.ValidRepo(e.Repo) {
		return PRPlan{}, 2
	}
	if candidate == "" {
		raw, err := e.Legacy(ctx, "", "pr_snapshot", number.String())
		if err != nil {
			return PRPlan{}, 2
		}
		candidate = raw
	}
	return e.planPR(ctx, number, candidate, e.prRepairPolicy)
}

type prPolicy func(context.Context, string, github.Number, string, github.Number) (string, error)

var prDigestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

func (e Engine) planPR(ctx context.Context, number github.Number, snapshot string, policy prPolicy) (PRPlan, int) {
	var s prIntakeSnapshot
	if json.Unmarshal([]byte(snapshot), &s) != nil {
		return PRPlan{}, 2
	}
	p := PRPlan{Number: number, Snapshot: snapshot}
	if !s.Trusted || e.prIntakeAbandoned(s) {
		return p, 1
	}
	if s.State == "MERGED" {
		return p, 3
	}
	if s.State != "OPEN" {
		return p, 1
	}
	repair, review := "", ""
	if s.Repair != nil {
		repair = *s.Repair
	}
	if s.Review != nil {
		review = *s.Review
	}
	p.Repair = repair
	selectRecord := func(role string, id github.Number, raw, prefix string) {
		p.Role, p.ID, p.Event = role, id, eventDigest(raw)
		p.Job = filepath.Join(e.State, "jobs", e.Repo, role+"-"+id.String())
		p.Record = filepath.Join(p.Job, prefix+p.Event+".event")
		p.Attempts = 0
	}
	pending := func() bool {
		fields, err := prRead(p.Record)
		if errors.Is(err, os.ErrNotExist) {
			return true
		}
		if err != nil {
			return false
		}
		if len(fields) < 2 || len(fields[0]) != 1 || fields[0][0] < '0' || fields[0][0] > '9' {
			return false
		}
		p.Attempts = int(fields[0][0] - '0')
		return p.Attempts < 3 && fields[1] == "started"
	}
	evidenceOrigin := ""
	finish := func() (PRPlan, int) {
		revision, err := snapshotTuple(snapshot, "head", "headRef", "base", "baseOid")
		if err != nil {
			return p, 2
		}
		value := p.Event + ":" + revision
		if evidenceOrigin != "" {
			value += ":" + evidenceOrigin + ":" + strconv.Itoa(p.Attempts)
		}
		if p.RepairGeneration != "" {
			value += ":" + p.RepairGeneration
		}
		if p.RepairOwner != "" {
			value += ":" + p.RepairOwner
		}
		p.Dispatch = eventDigest(value)
		return p, 0
	}
	if s.Issue.Valid() {
		raw, err := policy(ctx, snapshot, number, repair, s.Issue)
		if err != nil {
			return p, 2
		}
		var policyResult struct {
			Reason      string `json:"reason"`
			Reservation struct {
				Index json.RawMessage `json:"index"`
			} `json:"reservation"`
			Owner json.RawMessage `json:"ownerAuthorization"`
		}
		if json.Unmarshal([]byte(raw), &policyResult) != nil {
			return p, 2
		}
		if repair != "" && policyResult.Reason == "admit" {
			selectRecord("issue", s.Issue, "pr:"+number.String()+":repair:"+repair, "repair-"+number.String()+"-")
			if pending() {
				if len(policyResult.Reservation.Index) == 0 || string(policyResult.Reservation.Index) == "null" || string(policyResult.Reservation.Index) == "false" {
					return p, 2
				}
				var v any
				if json.Unmarshal(policyResult.Reservation.Index, &v) != nil {
					return p, 2
				}
				p.RepairGeneration = jqRawString(v)
				if len(policyResult.Owner) > 0 && string(policyResult.Owner) != "null" && string(policyResult.Owner) != "false" {
					var x any
					if json.Unmarshal(policyResult.Owner, &x) != nil {
						return p, 2
					}
					var b bytes.Buffer
					if json.Compact(&b, policyResult.Owner) != nil {
						return p, 2
					}
					p.RepairOwner = b.String()
					if str, ok := x.(string); ok {
						p.RepairOwner = str
					}
				}
				return finish()
			}
		}
	}
	mergeRecord := false
	if review != "" {
		selectRecord("pr", number, "review:"+review, "")
		path := p.Record + ".merge"
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil || !info.Mode().IsRegular():
			return p, 2
		default:
			mergeRecord = true
		}
		if mergeRecord && e.mergeEnabled() && s.MergeReady && s.Repair == nil {
			merge, err := readMergeReceipt(path)
			if err != nil {
				return p, 2
			}
			if fieldString(merge, "status") == "proposed" {
				return finish()
			}
		}
	}
	resultFile := filepath.Join(e.State, "jobs", e.Repo, "pr-"+number.String(), "review-result.pending")
	savedData, err := pendingReviewResult(resultFile)
	var saved struct {
		Event                        string `json:"event"`
		Head, HeadRef, Base, BaseOid string
	}
	if err == nil {
		if json.Unmarshal(savedData, &saved) != nil || !prDigestPattern.MatchString(saved.Event) {
			return p, 2
		}
	} else if !os.IsNotExist(err) {
		return p, 2
	}
	if review != "" {
		selectRecord("pr", number, "review:"+review, "")
		if !mergeRecord && pending() && p.Event != saved.Event {
			// A hold without a staged result may be an interrupted write.
			if _, err := os.Lstat(p.Record + ".hold"); !errors.Is(err, os.ErrNotExist) {
				return p, 2
			}
			return finish()
		}
	}
	if saved.Event != "" && s.Head == saved.Head && s.HeadRef == saved.HeadRef && s.Base == saved.Base && s.BaseOid == saved.BaseOid {
		selectRecord("pr", number, "deliver-review:"+saved.Event, "")
		p.DeliveryOnly = true
		return finish()
	}
	if review != "" && !mergeRecord && saved.Event == "" {
		if attempts, ok := e.evidencePlan(s, p); ok {
			evidenceOrigin = p.Event
			p.Event = evidenceReviewEvent(s.Head)
			p.Record = filepath.Join(p.Job, p.Event+".event")
			p.Attempts, p.EvidenceReview = attempts, true
			return finish()
		}
	}
	return p, 1
}

// A directory is not a saved result. It must be left untouched so an
// attempted stage fails in the result phase, rather than replacing it.
func pendingReviewResult(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, os.ErrNotExist
	}
	return readInitialFile(path)
}

func jqRawString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}
func (e Engine) prIntakeAbandoned(s prIntakeSnapshot) bool {
	const prefix = "issue-dev/issue-"
	if !strings.HasPrefix(s.HeadRef, prefix) {
		return false
	}
	text := strings.TrimPrefix(s.HeadRef, prefix)
	if len(text) == 0 || len(text) > 10 || text[0] == '0' {
		return false
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || !github.Number(n).Valid() {
		return false
	}
	path := filepath.Join(e.State, "jobs", e.Repo, "issue-"+text, "initial-abandoned")
	if _, err = os.Lstat(path); err != nil {
		return false
	}
	if s.Issue == github.Number(n) {
		return true
	}
	var marker struct {
		Target struct {
			Implementations []struct {
				Number github.Number `json:"number"`
			} `json:"implementations"`
		} `json:"target"`
	}
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &marker) != nil {
		return false
	}
	for _, pr := range marker.Target.Implementations {
		if pr.Number == s.Number {
			return true
		}
	}
	return false
}
