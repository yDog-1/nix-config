// Package verification defines the reviewed synthetic protocol checks. The
// fixture transport is in-memory: it never makes a real request or runs source.
package verification

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	Profile      = "synthetic-fixtures-v1"
	Categories   = "fixture-coverage,refusal-behavior"
	FixtureCount = 18
	deadline     = 2 // synthetic ticks; no waiting or wall-clock dependency
)

type Outcome string

const (
	Passed             Outcome = "pass"
	Incomplete         Outcome = "incomplete-evidence"
	Defect             Outcome = "code-defect"
	EnvironmentFailure Outcome = "environment-failure"
)

// Fixture supplies simulated wire responses, not verdicts. Position i is the
// reply to fixture-(i+1); null means no response fixture was supplied. Replies
// after the synthetic deadline are ambiguous, regardless of their contents.
type Fixture struct {
	Replies []*Reply `json:"replies"`
	Refusal *Reply   `json:"refusal"`
}

type Reply struct {
	AfterTicks uint8  `json:"after_ticks"`
	Status     int    `json:"status"`
	Body       string `json:"body"`
}

type Summary struct {
	Profile    string                `json:"profile"`
	Categories string                `json:"categories"`
	Digest     string                `json:"projection_sha256"`
	Fixtures   [FixtureCount]Outcome `json:"fixtures"`
	Refusal    string                `json:"refusal-control"`
	Outcome    Outcome               `json:"outcome"`
}

func FixtureID(index int) string { return fmt.Sprintf("fixture-%02d", index+1) }

func ParseFixture(raw string) (Fixture, bool) {
	var fixture Fixture
	if json.Unmarshal([]byte(raw), &fixture) != nil || len(fixture.Replies) != FixtureCount {
		return Fixture{}, false
	}
	// Canonical encoding rejects duplicate and unknown keys. Permit one final
	// newline in a committed fixture; the approved digest still covers it.
	canonical, err := json.Marshal(fixture)
	if err != nil || string(canonical) != strings.TrimSuffix(raw, "\n") {
		return Fixture{}, false
	}
	for _, reply := range append(fixture.Replies, fixture.Refusal) {
		if reply != nil && (reply.Status < 100 || reply.Status > 599 || len(reply.Body) > 512) {
			return Fixture{}, false
		}
	}
	return fixture, true
}

// probe runs a fixed synthetic request against the fixture transport. Only a
// correlated response with the expected status and wire schema proves an
// acceptance or a refusal. A late, mismatched or malformed reply proves neither.
func probe(id string, reply *Reply) string {
	if reply == nil {
		return "missing"
	}
	if reply.AfterTicks > deadline {
		return "ambiguous"
	}
	var payload struct {
		RequestID string `json:"request_id"`
		Lease     string `json:"lease,omitempty"`
		Error     string `json:"error,omitempty"`
	}
	if json.Unmarshal([]byte(reply.Body), &payload) != nil || payload.RequestID != id {
		return "ambiguous"
	}
	canonical, err := json.Marshal(payload)
	if err != nil || string(canonical) != reply.Body {
		return "ambiguous"
	}
	switch {
	case reply.Status == 200 && payload.Lease == "synthetic-lease" && payload.Error == "":
		return "accepted"
	case reply.Status == 403 && payload.Error == "policy_denied" && payload.Lease == "":
		return "known-refusal"
	default:
		return "ambiguous"
	}
}

func Evaluate(raw string) (Summary, bool) {
	fixture, ok := ParseFixture(raw)
	if !ok {
		return Summary{}, false
	}
	s := Summary{Profile: Profile, Categories: Categories, Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(raw))), Outcome: Passed}
	for i, reply := range fixture.Replies {
		s.Fixtures[i] = Incomplete
		switch probe(FixtureID(i), reply) {
		case "accepted":
			s.Fixtures[i] = Passed
		case "known-refusal":
			s.Fixtures[i] = Defect
		}
		s.note(s.Fixtures[i])
	}
	s.Refusal = probe("refusal-control", fixture.Refusal)
	switch s.Refusal {
	case "accepted":
		s.Refusal = "unexpected-acceptance"
		s.note(Defect)
	case "known-refusal":
	default:
		s.note(Incomplete)
	}
	return s, true
}

func (s *Summary) note(outcome Outcome) {
	if outcome == Defect || (s.Outcome == Passed && outcome == Incomplete) {
		s.Outcome = outcome
	}
}

func WorkerOutput(projection string) string {
	s, ok := Evaluate(projection)
	if !ok {
		return ""
	}
	return s.Canonical()
}

func (s Summary) Canonical() string {
	encoded, _ := json.Marshal(s) // no field can fail JSON encoding
	return string(encoded)
}
