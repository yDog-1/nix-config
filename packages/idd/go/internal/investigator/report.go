package investigator

import (
	"encoding/json"
	"strings"
)

const (
	SyntheticReportModel = "synthetic-report-v1"
	FixtureHeaderPresent = "fixture-header-present"
)

// ReportV1 is intentionally a closed vocabulary, not a free-text scrubber.
// Identity is attached by the controller from the independently approved pin.
// Evidence names a predicate over the pinned projection, not an excerpt from it.
type ReportV1 struct {
	Version        int       `json:"version"`
	Observation    string    `json:"observation"`
	Evidence       string    `json:"evidence"`
	Uncertainty    string    `json:"uncertainty"`
	Options        [2]string `json:"options"`
	Recommendation string    `json:"recommendation"`
}

func ProjectionReport(snapshot string) ReportV1 {
	r := ReportV1{
		Version: 1, Evidence: "projection-first-line-v1", Uncertainty: "synthetic-projection-only",
		Options: [2]string{"manual-review", "take-no-action"}, Recommendation: "manual-review",
	}
	first, _, _ := strings.Cut(snapshot, "\n")
	if first == "idd-synthetic-report-fixture-v1" {
		r.Observation = FixtureHeaderPresent
	} else {
		r.Observation = "fixture-header-absent"
	}
	return r
}

func SyntheticReport(snapshot string) string {
	encoded, _ := json.Marshal(ProjectionReport(snapshot))
	return string(encoded)
}

// ValidateReport compares against the canonical typed encoding of the report
// independently derived from the approved evidence. This rejects wrong types,
// missing/unknown/duplicate keys, extra text, and unsubstantiated claims. No
// bytes from the worker's output are returned to the publishing code.
func ValidateReport(result Result, pin Approval, snapshot string) (ReportV1, bool) {
	if result.Input != pin || !pin.Matches(snapshot) || len(result.Text) > MaxOutput || result.Text != SyntheticReport(snapshot) {
		return ReportV1{}, false
	}
	return ProjectionReport(snapshot), true
}
