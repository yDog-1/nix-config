// Package project implements a one-way, optional ProjectV2 read model. It is
// deliberately independent of the controller's authorization and dispatch APIs.
package project

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

type State string

const (
	Backlog       State = "backlog"
	Waiting       State = "waiting"
	Implementing  State = "implementing"
	Investigating State = "investigating"
	ReviewPending State = "review_pending"
	Repairing     State = "repairing"
	Blocked       State = "blocked"
	Completed     State = "completed"
	Abandoned     State = "abandoned"
	Unknown       State = "unknown"
)

func validState(s State) bool {
	switch s {
	case Backlog, Waiting, Implementing, Investigating, ReviewPending, Repairing, Blocked, Completed, Abandoned, Unknown:
		return true
	}
	return false
}

type Config struct {
	Version              int              `json:"version"`
	Enabled              bool             `json:"enabled"`
	DryRun               *bool            `json:"dry_run"`
	Owner                string           `json:"project_owner"`
	ID                   string           `json:"project_id"`
	Repos                []string         `json:"repositories"`
	Include              []State          `json:"include"`
	StatusField          string           `json:"status_field_id"`
	Options              map[State]string `json:"status_options"`
	DetailsField         string           `json:"details_field_id"`
	NoExternalAutomation bool             `json:"external_automation_disabled"`
}

var loginPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
var repoPattern = regexp.MustCompile(`(?i)^ydog-1/[a-z0-9_][a-z0-9_.-]{0,99}$`)
var idPattern = regexp.MustCompile(`^[A-Za-z0-9_+/=-]{1,200}$`)

func (c Config) Writes() bool { return c.Enabled && c.DryRun != nil && !*c.DryRun }

func (c Config) Validate() error {
	if c.Version != 1 || !loginPattern.MatchString(c.Owner) || !idPattern.MatchString(c.ID) || !idPattern.MatchString(c.StatusField) ||
		(c.DetailsField != "" && (!idPattern.MatchString(c.DetailsField) || c.DetailsField == c.StatusField)) {
		return errors.New("invalid version, Project owner/ID, or field ID")
	}
	if len(c.Repos) == 0 || len(c.Repos) > 32 {
		return errors.New("configure 1–32 managed repositories")
	}
	seen := map[string]bool{}
	for _, r := range c.Repos {
		key := strings.ToLower(r)
		if !repoPattern.MatchString(r) || seen[key] {
			return errors.New("invalid or repeated managed repository")
		}
		seen[key] = true
	}
	if len(c.Include) == 0 {
		return errors.New("configure at least one included lifecycle state")
	}
	states := map[State]bool{}
	for _, s := range c.Include {
		if !validState(s) || states[s] {
			return errors.New("invalid or repeated included lifecycle state")
		}
		states[s] = true
		if !idPattern.MatchString(c.Options[s]) {
			return fmt.Errorf("missing option ID for %s", s)
		}
	}
	for s, id := range c.Options {
		if !validState(s) || !idPattern.MatchString(id) {
			return errors.New("invalid status mapping")
		}
	}
	if c.Writes() && !c.NoExternalAutomation {
		return errors.New("writes require confirming external automation is disabled")
	}
	return nil
}

func Load(path string) (Config, error) {
	var c Config
	f, err := os.OpenFile(path, os.O_RDONLY|nonblock, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return c, os.ErrNotExist
		}
		return c, errors.New("cannot open project configuration")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return c, errors.New("not a regular project configuration")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 32769))
	if err != nil || len(raw) > 32768 || !uniqueKeys(json.NewDecoder(bytes.NewReader(raw))) {
		return c, errors.New("malformed or duplicate project configuration keys")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&c) != nil || d.Decode(new(any)) != io.EOF {
		return c, errors.New("invalid project configuration schema")
	}
	return c, c.Validate()
}

// encoding/json otherwise silently accepts repeated, including case-folded,
// keys: a second mapping or write switch must not override the first.
func uniqueKeys(d *json.Decoder) bool {
	var value func(int) bool
	value = func(depth int) bool {
		if depth > 8 {
			return false
		}
		t, err := d.Token()
		if err != nil {
			return false
		}
		switch t {
		case json.Delim('{'), json.Delim('['):
			keys := map[string]bool{}
			for d.More() {
				if t == json.Delim('{') {
					key, err := d.Token()
					name, ok := key.(string)
					name = strings.ToLower(name)
					if err != nil || !ok || keys[name] {
						return false
					}
					keys[name] = true
				}
				if !value(depth + 1) {
					return false
				}
			}
			_, err := d.Token()
			return err == nil
		default:
			return true
		}
	}
	return value(0)
}
