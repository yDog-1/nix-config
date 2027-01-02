package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"idd/internal/controller"
	"idd/internal/github"
)

type verificationFile struct {
	Version              int                        `json:"version"`
	Enabled              bool                       `json:"enabled"`
	Request              github.VerificationRequest `json:"request"`
	GitDir               string                     `json:"git_dir"`
	ConfirmAbsentAttempt uint64                     `json:"confirm_absent_attempt,omitempty"`
}

var errVerificationConfig = errors.New("verification requires an explicit private configuration file with valid request pins")

func loadVerification(path, repo string) (controller.VerificationConfig, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return controller.VerificationConfig{}, errVerificationConfig
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return controller.VerificationConfig{}, errVerificationConfig
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return controller.VerificationConfig{}, errVerificationConfig
	}
	const limit = 8192
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) > limit || !uniqueVerificationFields(json.NewDecoder(bytes.NewReader(raw)), 2) {
		return controller.VerificationConfig{}, errVerificationConfig
	}
	var c verificationFile
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&c) != nil || decoder.Decode(new(any)) != io.EOF || c.Version != 1 || !c.Enabled ||
		c.Request.Repo != repo || !c.Request.Valid() || !filepath.IsAbs(c.GitDir) || filepath.Clean(c.GitDir) != c.GitDir {
		return controller.VerificationConfig{}, errVerificationConfig
	}
	return controller.VerificationConfig{
		Enabled: true, Allowlist: []string{repo}, Request: c.Request,
		GitDir: c.GitDir, ConfirmAbsentAttempt: c.ConfirmAbsentAttempt,
	}, nil
}

// The approval schema is two levels of objects and scalar fields, with no
// arrays. Reject repeated (including case-folded) keys before typed decoding.
func uniqueVerificationFields(d *json.Decoder, depth int) bool {
	first, err := d.Token()
	if err != nil || first != json.Delim('{') {
		return false
	}
	seen := map[string]bool{}
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		key = strings.ToLower(key)
		if err != nil || !ok || seen[key] {
			return false
		}
		seen[key] = true
		if key == "request" && depth == 2 {
			if !uniqueVerificationFields(d, 1) {
				return false
			}
		} else if scalar, err := d.Token(); err != nil {
			return false
		} else if _, nested := scalar.(json.Delim); nested || scalar == nil {
			return false
		}
	}
	end, err := d.Token()
	return err == nil && end == json.Delim('}')
}

func verifyEvidence(ctx context.Context, e controller.Engine, args []string, allowed bool) int {
	if len(args) != 3 || !allowed {
		e.Log("usage: issue-dev verify-evidence OWNER/REPO /absolute/private/verification.json (repository must be allowlisted)")
		return 2
	}
	cfg, err := loadVerification(args[2], e.Repo)
	if err != nil {
		e.Log("%v", err)
		return 2
	}
	root := filepath.Dir(filepath.Dir(e.Runtime))
	cfg.Backend.Worker = filepath.Join(root, "libexec", "idd-investigator-worker")
	cfg.ReviewSnapshot = e.VerificationReviewSnapshot
	cfg.Backend.Bubblewrap, _ = filepath.EvalSymlinks(filepath.Join(root, "libexec", "idd-bwrap"))
	api, err := github.New(e.Repo, e.Runtime, e.State, e.Config)
	if err != nil {
		return 2
	}
	result, err := controller.DeliverVerification(ctx, api, cfg, e.State)
	if result.Delivery != "" {
		fmt.Fprintf(e.Stdout, "verification: delivery=%s outcome=%s\n", result.Delivery, result.Outcome)
	}
	if err != nil {
		e.Log("verification: %v", err)
		return 1
	}
	return 0 // report delivery, not a product or CI verdict
}
