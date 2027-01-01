// Package verification defines the closed vocabulary of the reviewed synthetic
// test profile. It neither runs repository code nor has an adapter for commands.
package verification

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

const (
	Profile = "synthetic-fixtures-v1"
	// V1 supports exactly this pair. A request for any other evidence is manual.
	Categories   = "fixture-coverage,refusal-behavior"
	FixtureCount = 18
)

type Outcome string

const (
	Passed             Outcome = "pass"
	Incomplete         Outcome = "incomplete-evidence"
	Defect             Outcome = "code-defect"
	EnvironmentFailure Outcome = "environment-failure"
)

// Projection is the approved synthetic input, not logs or instructions. Every
// position names a fixed test (fixture-01 through fixture-18) whose positive
// control expects "allowed". The negative control expects an explicit refusal.
// A missing observation must be represented explicitly, not omitted.
type Projection struct {
	Fixtures []string `json:"fixtures"`
	Refusal  string   `json:"refusal"`
}

type Summary struct {
	Profile    string                `json:"profile"`
	Categories string                `json:"categories"`
	Digest     string                `json:"projection_sha256"`
	Fixtures   [FixtureCount]Outcome `json:"fixtures"`
	Refusal    string                `json:"refusal-control"`
	Outcome    Outcome               `json:"outcome"`
}

func Evaluate(projection string) (Summary, bool) {
	var input Projection
	if json.Unmarshal([]byte(projection), &input) != nil || len(input.Fixtures) != FixtureCount {
		return Summary{}, false
	}
	// Reject unknown, duplicate and noncanonical input, including trailing data.
	canonical, err := json.Marshal(input)
	if err != nil || string(canonical) != projection {
		return Summary{}, false
	}
	s := Summary{Profile: Profile, Categories: Categories, Digest: fmt.Sprintf("%x", sha256.Sum256(canonical)), Outcome: Passed}
	for i, got := range input.Fixtures {
		switch got {
		case "allowed":
			s.Fixtures[i] = Passed
		case "denied":
			s.Fixtures[i], s.Outcome = Defect, Defect
		case "missing":
			s.Fixtures[i] = Incomplete
			if s.Outcome == Passed {
				s.Outcome = Incomplete
			}
		default:
			return Summary{}, false
		}
	}
	switch input.Refusal {
	case "explicit-refusal":
		s.Refusal = "known-refusal"
	case "accepted":
		s.Refusal, s.Outcome = "unexpected-acceptance", Defect
	case "timeout", "missing":
		s.Refusal = "ambiguous"
		if input.Refusal == "missing" {
			s.Refusal = "missing"
		}
		if s.Outcome == Passed {
			s.Outcome = Incomplete
		}
	default:
		return Summary{}, false
	}
	return s, true
}

// WorkerOutput is the only output accepted for the approved projection. The
// controller independently evaluates the predicates and compares these bytes.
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
