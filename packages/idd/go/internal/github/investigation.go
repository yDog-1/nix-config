// Package github adapts GitHub CLI reads and exposes narrowly scoped writes.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"idd/internal/command"
)

var repoSyntax = regexp.MustCompile(`^yDog-1/[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func ValidRepo(repo string) bool { return repoSyntax.MatchString(repo) }

// Client uses the reference normalizer for the raw API boundary so the Go
// dispatcher does not maintain a second implementation of that validation.
// Writes bypass the read adapter and use fixed methods and endpoints.
type Client struct {
	repo, runtime, state, config string
}

func New(repo, runtime, state, config string) (Client, error) {
	if !ValidRepo(repo) {
		return Client{}, errors.New("invalid managed repository")
	}
	return Client{repo: repo, runtime: runtime, state: state, config: config}, nil
}

func (c Client) Repository() string { return c.repo }

type Number int64

func (n Number) Valid() bool    { return 1 <= n && n <= 9999999999 }
func (n Number) String() string { return strconv.FormatInt(int64(n), 10) }

type InvestigationKind string

const (
	Conflict  InvestigationKind = "conflict"
	Requested InvestigationKind = "requested"
)

type IssueIdentity struct {
	ID     string `json:"id"`
	Number Number `json:"number"`
}

type Issue struct {
	HasPR         bool              `json:"hasPR"`
	Investigation InvestigationKind `json:"investigation"`
	ID            string            `json:"issueId"`
	Owned         bool              `json:"owned"`
	Open          bool              `json:"open"`
	Leaf          bool              `json:"leaf"`
	Parent        *IssueIdentity    `json:"parent"`
	raw           string
}

type ParentGrant struct {
	ID       string          `json:"id"`
	Children []IssueIdentity `json:"children"`
}

func (s Issue) SameSnapshot(other Issue) bool {
	return s.raw != "" && s.raw == other.raw
}

type Comment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
	User *struct {
		Type  string `json:"type"`
		Login string `json:"login"`
	} `json:"user"`
}

// Only the fixed read interfaces below are callable through this adapter.
// Repository names and issue numbers are data, never shell source.
const readAdapter = `
set -euo pipefail
runtime_dir=$1 repo=$2 state=$3 config_dir=$4
source "$runtime_dir/github.sh"
gh() { timeout --foreground --kill-after=1s 2s gh "$@"; }
case $5 in
  investigation-queue) _issue_dev_snapshot investigation-queue '' ;;
  issue) issue_snapshot "$6" ;;
  autopilot-parent) _issue_dev_snapshot autopilot-parent "$6" ;;
  dependencies) issue_dependencies "$6" ;;
  comments) issue_comments "$6" ;;
  *) exit 2 ;;
esac
`

func (c Client) read(ctx context.Context, action string, n Number) (string, error) {
	if action != "investigation-queue" && !n.Valid() {
		return "", errors.New("invalid Issue number")
	}
	// The payload command has a 2s watchdog plus 1s termination grace. Keep
	// an outer bound for local decoding, pipe draining, and probe subprocesses.
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return command.Run(ctx, "bash", "--noprofile", "--norc", "-c", readAdapter, "idd-read", c.runtime, c.repo, c.state, c.config, action, n.String())
}

func (c Client) InvestigationQueue(ctx context.Context) ([]Number, error) {
	queue, err := decode[[]Number](c.read(ctx, "investigation-queue", 0))
	if err == nil && queue == nil {
		err = errors.New("missing investigation queue")
	}
	return queue, err
}

func (c Client) Issue(ctx context.Context, n Number) (Issue, error) {
	var result Issue
	raw, err := c.read(ctx, "issue", n)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &result)
		result.raw = raw
	}
	return result, err
}

func (c Client) ParentGrant(ctx context.Context, n Number) (ParentGrant, error) {
	return decode[ParentGrant](c.read(ctx, "autopilot-parent", n))
}

func (c Client) DependenciesReady(ctx context.Context, n Number) (bool, error) {
	type report struct {
		Ready bool `json:"ready"`
	}
	result, err := decode[report](c.read(ctx, "dependencies", n))
	return result.Ready, err
}

func (c Client) Comments(ctx context.Context, n Number) ([]Comment, error) {
	result, err := decode[[]Comment](c.read(ctx, "comments", n))
	if err == nil && result == nil {
		err = errors.New("missing comment listing")
	}
	return result, err
}

func decode[T any](raw string, err error) (T, error) {
	var value T
	if err != nil {
		return value, err
	}
	err = json.Unmarshal([]byte(raw), &value)
	return value, err
}

func (c Client) OwnerAccount(ctx context.Context) (bool, error) {
	login, err := c.gh(ctx, "user", "--jq", ".login")
	return login == "yDog-1", err
}

// PostStatus and PatchStatus perform exactly one request, with no retries.
// The controller must check the enable switch and verify the target and
// owner immediately before invoking them.
func (c Client) PostStatus(ctx context.Context, issue Number, body string) error {
	if !issue.Valid() {
		return errors.New("invalid Issue number")
	}
	_, err := c.gh(ctx, "--method", "POST", fmt.Sprintf("repos/%s/issues/%s/comments", c.repo, issue), "-f", "body="+body)
	return err
}

func (c Client) PatchStatus(ctx context.Context, id int64, body string) error {
	if id <= 0 {
		return errors.New("invalid comment ID")
	}
	_, err := c.gh(ctx, "--method", "PATCH", fmt.Sprintf("repos/%s/issues/comments/%d", c.repo, id), "-f", "body="+body)
	return err
}

func (c Client) gh(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return command.Run(ctx, "timeout", append([]string{"--foreground", "--kill-after=1s", "2s", "gh", "api"}, args...)...)
}
