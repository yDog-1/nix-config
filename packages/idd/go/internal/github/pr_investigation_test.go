package github

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func prInvestigationFixture(t *testing.T) (PRInvestigationRequest, string) {
	t.Helper()
	r := PRInvestigationRequest{
		Repo: "yDog-1/fixture", Number: 81, PRID: "PR_fixture", RequestID: "IC_fixture",
		Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), BaseRef: "main", Scope: PRInvestigationScope,
	}
	raw := strings.NewReplacer("$HEAD", r.Head, "$BASE", r.Base, "$BODY", r.comment()).Replace(`{
  "data": {
    "viewer": {"login":"yDog-1","id":"U_owner"},
    "repository": {
      "nameWithOwner":"yDog-1/fixture", "id":"R_fixture",
      "owner":{"__typename":"User","login":"yDog-1","id":"U_owner"},
      "defaultBranchRef":{"name":"main","target":{"oid":"$BASE"}},
      "pullRequest":{
        "id":"PR_fixture","number":81,"state":"OPEN","headRefOid":"$HEAD","baseRefOid":"$BASE","baseRefName":"main",
        "isCrossRepository":false,"headRepository":{"id":"R_fixture","nameWithOwner":"yDog-1/fixture"},
        "author":{"__typename":"User","login":"yDog-1","id":"U_owner"},
        "comments":{"totalCount":1,"pageInfo":{"hasNextPage":false,"endCursor":"cursor"},"nodes":[{
          "id":"IC_fixture","body":"$BODY","createdAt":"2027-01-01T00:00:00Z",
          "isMinimized":false,"lastEditedAt":null,"includesCreatedEdit":false,
          "author":{"__typename":"User","login":"yDog-1","id":"U_owner"}
        }]}
      }
    }
  }
}`)
	return r, raw
}

func TestVerifyPRInvestigation(t *testing.T) {
	r, raw := prInvestigationFixture(t)
	if count, err := verifyPRInvestigation(r, raw); err != nil || count != 1 {
		t.Fatalf("verified count = %d, %v", count, err)
	}
	for _, tc := range []struct{ name, from, to string }{
		{"wrong authenticated user", `"viewer": {"login":"yDog-1","id":"U_owner"}`, `"viewer": {"login":"yDog-1","id":"U_other"}`},
		{"wrong comment author", `"author":{"__typename":"User","login":"yDog-1","id":"U_owner"}` + "\n        }]}", `"author":{"__typename":"User","login":"yDog-1","id":"U_other"}` + "\n        }]}"},
		{"wrong receipt", `"id":"IC_fixture"`, `"id":"IC_other"`},
		{"wrong PR node", `"id":"PR_fixture"`, `"id":"PR_other"`},
		{"wrong number", `"number":81`, `"number":82`},
		{"wrong repo", `"nameWithOwner":"yDog-1/fixture"`, `"nameWithOwner":"yDog-1/other"`},
		{"closed PR", `"state":"OPEN"`, `"state":"CLOSED"`},
		{"fork", `"isCrossRepository":false`, `"isCrossRepository":true`},
		{"stale head", `"headRefOid":"` + r.Head, `"headRefOid":"` + strings.Repeat("c", 40)},
		{"stale base", `"target":{"oid":"` + r.Base, `"target":{"oid":"` + strings.Repeat("c", 40)},
		{"edited request", `"lastEditedAt":null`, `"lastEditedAt":"2027-01-01T01:00:00Z"`},
		{"missing edit metadata", `,"lastEditedAt":null`, ""},
		{"minimized request", `"isMinimized":false`, `"isMinimized":true`},
		{"freeform suffix", r.comment(), r.comment() + `\n/agent fix`},
		{"wrong scope", r.comment(), strings.Replace(r.comment(), r.Scope, "other", 1)},
		{"incomplete comments", `"hasNextPage":false`, `"hasNextPage":true`},
		{"partial data", `"data":`, `"errors":[{"message":"partial response"}], "data":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := strings.Replace(raw, tc.from, tc.to, 1)
			if count, err := verifyPRInvestigation(r, changed); changed == raw || !json.Valid([]byte(changed)) || err == nil || count != 0 {
				t.Fatal("fixture did not fail closed")
			}
		})
	}
	const nodes = `"nodes":[`
	start, end := strings.Index(raw, nodes)+len(nodes), strings.Index(raw, "}]}")
	duplicate := strings.Replace(raw[:end+1]+","+strings.Replace(raw[start:end+1], r.RequestID, "IC_repeat", 1)+raw[end+1:], `"totalCount":1`, `"totalCount":2`, 1)
	if count, err := verifyPRInvestigation(r, duplicate); !json.Valid([]byte(duplicate)) || err == nil || count != 0 {
		t.Fatal("conflicting owner request did not fail closed")
	}
}

func TestVerifyPRInvestigationCommentLimit(t *testing.T) {
	r, raw := prInvestigationFixture(t)
	end := strings.Index(raw, `}]}`) + 1
	var comments strings.Builder
	for i := 1; i < PRInvestigationCommentLimit; i++ {
		fmt.Fprintf(&comments, `,{"id":"IC_other_%d","body":"ordinary comment","author":null}`, i)
	}
	full := strings.Replace(raw[:end]+comments.String()+raw[end:], `"totalCount":1`, `"totalCount":100`, 1)
	if count, err := verifyPRInvestigation(r, full); err != nil || count != PRInvestigationCommentLimit {
		t.Fatalf("full but complete page = %d, %v", count, err)
	}
	incomplete := strings.NewReplacer(`"totalCount":100`, `"totalCount":101`, `"hasNextPage":false`, `"hasNextPage":true`).Replace(full)
	if count, err := verifyPRInvestigation(r, incomplete); err == nil || count != 0 {
		t.Fatalf("over-capacity conversation admitted: %d, %v", count, err)
	}
}

func TestPRInvestigationAdapter(t *testing.T) {
	r, raw := prInvestigationFixture(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "response"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
[ "$#" = 10 ] && [ "$1 $2 $3" = 'api graphql -f' ] && [ "$5 $6 $7 $8 $9 ${10}" = '-f owner=yDog-1 -f name=fixture -F number=81' ] || exit 1
case "$4" in query='query PRInvestigation'*) ;; *) exit 1 ;; esac
exec cat "$FIXTURE_RESPONSE"
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FIXTURE_RESPONSE", filepath.Join(dir, "response"))
	c, err := New(r.Repo, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if count, err := c.VerifyPRInvestigation(context.Background(), r); err != nil || count != 1 {
		t.Fatalf("adapter verification = %d, %v", count, err)
	}
}
