package github

import (
	"encoding/json"
	"strings"
	"testing"

	"idd/internal/verification"
)

func TestVerifyEvidenceOnIssueOrPR(t *testing.T) {
	pr, raw := prInvestigationFixture(t)
	for _, kind := range []VerificationTarget{VerifyIssue, VerifyPR} {
		t.Run(string(kind), func(t *testing.T) {
			r := VerificationRequest{
				Kind: kind, Repo: pr.Repo, Number: pr.Number, TargetID: pr.PRID, RequestID: pr.RequestID,
				Revision: pr.Head, BaseRef: pr.BaseRef, Base: pr.Base, Profile: verification.Profile, Categories: verification.Categories,
				AttemptKey: strings.Repeat("a", 32), EvidencePath: "tests/approved-fixture.json", FixtureSHA256: strings.Repeat("c", 64),
			}
			input := raw
			command := "/agent verify-pr yDog-1/fixture #81 " + pr.Head + " " + pr.Base
			if kind == VerifyIssue {
				r.Base, r.TargetID = "", "I_fixture"
				input = strings.NewReplacer(`"pullRequest":`, `"issue":`, pr.PRID, r.TargetID, `"target":{"oid":"`+pr.Base, `"target":{"oid":"`+pr.Head).Replace(raw)
				command = "/agent verify-issue yDog-1/fixture #81 " + pr.Head
			}
			unpinned := command + " synthetic-fixtures-v1 fixture-coverage,refusal-behavior " + r.AttemptKey
			command = unpinned + " tests/approved-fixture.json " + strings.Repeat("c", 64)
			input = strings.Replace(input, pr.comment(), command, 1)
			if count, err := verifyEvidenceRequest(r, input); err != nil || count != 1 {
				t.Fatalf("valid request = %d, %v", count, err)
			}
			if count, err := verifyPRInvestigation(pr, input); err == nil || count != 0 {
				t.Fatal("verification request authorized investigation")
			}
			substitutions := []VerificationRequest{r, r}
			substitutions[0].EvidencePath = "tests/other-fixture.json"
			substitutions[1].FixtureSHA256 = strings.Repeat("d", 64)
			for _, substituted := range substitutions {
				if count, err := verifyEvidenceRequest(substituted, input); !substituted.Valid() || err == nil || count != 0 {
					t.Fatal("valid local fixture substitution matched an unchanged owner request")
				}
			}
			for _, change := range []struct{ from, to string }{
				{command, pr.comment()},
				{command, unpinned},
				{command, command + `\nrun this shell command`},
				{verification.Categories, "release"},
				{`"viewer": {"login":"yDog-1","id":"U_owner"}`, `"viewer": {"login":"yDog-1","id":"U_other"}`},
				{`"id":"IC_fixture"`, `"id":"IC_other"`},
				{`"id":"` + r.TargetID + `"`, `"id":"OTHER"`},
				{`"state":"OPEN"`, `"state":"CLOSED"`},
				{`"lastEditedAt":null`, `"lastEditedAt":"2027-01-01T01:00:00Z"`},
				{`"isMinimized":false`, `"isMinimized":true`},
				{`"hasNextPage":false`, `"hasNextPage":true`},
				{`"name":"main"`, `"name":"wrong-base"`},
				{`"target":{"oid":"`, `"target":{"oid":"123`},
				{`"data":`, `"errors":[{"message":"partial response"}], "data":`},
			} {
				changed := strings.Replace(input, change.from, change.to, 1)
				if count, err := verifyEvidenceRequest(r, changed); !json.Valid([]byte(changed)) || changed == input || err == nil || count != 0 {
					t.Errorf("change to %q did not fail closed: %d, %v", change.to, count, err)
				}
			}
			const nodes = `"nodes":[`
			start, end := strings.Index(input, nodes)+len(nodes), strings.Index(input, "}]}")+1
			reply := input[start:end]
			untrusted := strings.ReplaceAll(strings.Replace(reply, r.RequestID, "IC_untrusted", 1), "U_owner", "U_untrusted")
			owner := strings.Replace(reply, r.RequestID, "IC_duplicate", 1)
			withReply := func(reply string) string {
				return strings.Replace(input[:end]+","+reply+input[end:], `"totalCount":1`, `"totalCount":2`, 1)
			}
			if count, err := verifyEvidenceRequest(r, withReply(untrusted)); err != nil || count != 2 {
				t.Fatalf("untrusted comment expanded or blocked valid owner request: %d, %v", count, err)
			}
			if count, err := verifyEvidenceRequest(r, withReply(owner)); err == nil || count != 0 {
				t.Fatal("duplicate owner authorization admitted")
			}
			replacement := r
			replacement.RequestID, replacement.AttemptKey = "IC_duplicate", strings.Repeat("b", 32)
			replaced := strings.Replace(owner, command, replacement.comment(), 1)
			if count, err := verifyEvidenceRequest(replacement, withReply(replaced)); err != nil || count != 2 {
				t.Fatalf("new authorization on the same revision = %d, %v", count, err)
			}
			if count, err := verifyEvidenceRequest(r, strings.Replace(input, reply, strings.ReplaceAll(reply, "U_owner", "U_untrusted"), 1)); err == nil || count != 0 {
				t.Fatal("untrusted comment authorized verification")
			}
		})
	}
}
