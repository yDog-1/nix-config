package controller

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"idd/internal/command"
	"idd/internal/investigator"
)

// readVerificationFixture uses only a trusted local Git object database. It
// never checks out a file, applies filters, follows a tree symlink, or fetches
// a missing object. It returns exact blob bytes, including a final newline.
func readVerificationFixture(ctx context.Context, cfg VerificationConfig) (string, error) {
	if !filepath.IsAbs(cfg.GitDir) || filepath.Clean(cfg.GitDir) != cfg.GitDir || !cfg.Request.Valid() || !validEvidencePath(cfg.EvidencePath) {
		return "", errVerificationManual
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	read := func(args ...string) (string, error) {
		cmd := command.Process(ctx, "git", append([]string{
			"--no-replace-objects", "--no-lazy-fetch", "--git-dir=" + cfg.GitDir,
		}, args...)...)
		cmd.Dir = "/"
		cmd.Env = slices.DeleteFunc(cmd.Env, func(v string) bool { return strings.HasPrefix(v, "GIT_") })
		cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
		var out fixtureOutput
		cmd.Stdout = &out
		if err := cmd.Run(); err != nil || ctx.Err() != nil {
			return "", errVerificationManual
		}
		return out.buf.String(), nil
	}
	revision := cfg.Request.Revision
	if typ, err := read("cat-file", "-t", revision); err != nil || typ != "commit\n" {
		return "", errVerificationManual
	}
	entry, err := read("ls-tree", revision, "--", cfg.EvidencePath)
	meta, path, ok := strings.Cut(entry, "\t")
	parts := strings.Split(meta, " ")
	if err != nil || !ok || path != cfg.EvidencePath+"\n" || len(parts) != 3 ||
		(parts[0] != "100644" && parts[0] != "100755") || parts[1] != "blob" || !verificationBlobID.MatchString(parts[2]) {
		return "", errVerificationManual
	}
	if raw, err := read("cat-file", "blob", parts[2]); err == nil && cfg.Approval.Matches(raw) {
		return raw, nil
	}
	return "", errVerificationManual
}

type fixtureOutput struct{ buf bytes.Buffer }

func (f *fixtureOutput) Write(p []byte) (int, error) {
	if len(p) > investigator.MaxSnapshot-f.buf.Len() {
		return 0, errors.New("verification fixture exceeds limit")
	}
	return f.buf.Write(p)
}
