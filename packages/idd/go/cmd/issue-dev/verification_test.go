package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/controller"
	"idd/internal/github"
	"idd/internal/verification"
)

func TestOperatorVerificationConfiguration(t *testing.T) {
	root := t.TempDir()
	repo := "yDog-1/fixture"
	path := filepath.Join(root, "verification.json")
	for _, kind := range []github.VerificationTarget{github.VerifyIssue, github.VerifyPR} {
		t.Run(string(kind), func(t *testing.T) {
			r := github.VerificationRequest{
				Kind: kind, Repo: repo, Number: 7, TargetID: "TARGET_1", RequestID: "IC_1", AttemptKey: strings.Repeat("a", 32),
				Revision: strings.Repeat("b", 40), BaseRef: "main", Profile: verification.Profile, Categories: verification.Categories,
				EvidencePath: "tests/fixture.json", FixtureSHA256: strings.Repeat("d", 64),
			}
			if kind == github.VerifyPR {
				r.Base = strings.Repeat("c", 40)
			}
			c := verificationFile{Version: 1, Enabled: true, Request: r, GitDir: filepath.Join(root, "nonexistent.git")}
			data, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			write := func(data []byte) {
				t.Helper()
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(data)
			cfg, err := loadVerification(path, repo)
			if err != nil || cfg.Request != r || !cfg.Enabled {
				t.Fatalf("loaded configuration = %+v, %v", cfg, err)
			}
			// Dispatch through the real subcommand. The missing Git object DB
			// must fail locally before it could read or write on GitHub.
			var stderr bytes.Buffer
			e := controller.Engine{Config: root, State: root, Runtime: filepath.Join(root, "share", "issue-dev"), Stderr: &stderr, Stdout: io.Discard}
			if err := os.WriteFile(filepath.Join(root, "enabled"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if code := runAction(context.Background(), e, []string{"verify-evidence", repo, path}); code != 2 {
				t.Fatalf("repo outside the allowlist returned %d", code)
			}
			if err := os.WriteFile(filepath.Join(root, "repos"), []byte(repo+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			stderr.Reset()
			if code := runAction(context.Background(), e, []string{"verify-evidence", repo, path}); code != 1 || !strings.Contains(stderr.String(), "manual evidence required") {
				t.Fatalf("command did not reach the fixture gate: %d %s", code, stderr.String())
			}
			if err := os.Remove(filepath.Join(root, "repos")); err != nil {
				t.Fatal(err)
			}
			for _, bad := range []string{
				strings.Replace(string(data), `"enabled":true`, `"enabled":false`, 1),
				strings.Replace(string(data), `"enabled":true`, `"enabled":false,"Enabled":true`, 1),
				strings.Replace(string(data), `"kind":`, `"Kind":"other","kind":`, 1),
				strings.Replace(string(data), `"enabled":true`, `"enabled":true,"command":"run"`, 1),
				strings.Replace(string(data), `"enabled":true`, `"enabled":true,"evidence_path":"tests/extra.json"`, 1),
				strings.Replace(string(data), `,"fixture_sha256":"`+r.FixtureSHA256+`"`, "", 1),
			} {
				write([]byte(bad))
				if _, err := loadVerification(path, repo); err == nil {
					t.Fatal("malformed configuration accepted")
				}
			}
			write(data)
			if err := os.Chmod(path, 0644); err != nil {
				t.Fatal(err)
			}
			if _, err := loadVerification(path, repo); err == nil {
				t.Fatal("non-private configuration accepted")
			}
			if err := os.Chmod(path, 0600); err != nil {
				t.Fatal(err)
			}
		})
	}
}
