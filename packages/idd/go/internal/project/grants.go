package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"idd/internal/command"
	"idd/internal/github"
)

// parentGrant uses the controller's query and normalizer, but fetches with the
// Project reader's credential and request limits. It never calls the dispatch
// verifier, reads the worker's gh credential, or logs Issue bodies.
func (gh *GitHub) parentGrant(ctx context.Context, parent Ref) (github.ParentGrant, error) {
	unavailable := errors.New("owner parent grant unavailable")
	var grant github.ParentGrant
	query, err := os.ReadFile(filepath.Join(gh.runtime, "autopilot-parent.graphql"))
	if err != nil {
		return grant, unavailable
	}
	repo := parent.Repository.NameWithOwner
	owner, name, _ := strings.Cut(repo, "/")
	var payload json.RawMessage
	if err := gh.g.read(ctx, "owner parent grant", string(query), map[string]any{"owner": owner, "name": name, "number": parent.Number}, &payload); err != nil {
		return grant, err
	}
	envelope, err := json.Marshal(map[string]json.RawMessage{"data": payload})
	if err != nil {
		return grant, unavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	number := github.Number(parent.Number).String()
	normalized, err := command.Capture(ctx, bytes.NewReader(envelope), "jq", "-ces", "--arg", "kind", "autopilot-parent", "--arg", "repo", repo,
		"--arg", "number", number, "--arg", "head", "issue-dev/issue-"+number, "--argjson", "checkPolicy", "null", "-f", filepath.Join(gh.runtime, "github.jq"))
	if err != nil || json.Unmarshal([]byte(normalized), &grant) != nil || grant.ID != parent.ID || grant.Children == nil {
		return github.ParentGrant{}, unavailable
	}
	return grant, nil
}
