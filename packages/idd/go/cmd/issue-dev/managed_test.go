package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/controller"
)

func TestManagedGenerationStatusChecksLegacyPath(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		setup      func(*testing.T, string)
	}{
		{"no old generation", "generation not enrolled", func(t *testing.T, old string) {
			putLegacyEvidence(t, old, "enabled", "")
		}},
		{"enrolled", "legacy generation exists", func(t *testing.T, old string) {
			putLegacyEvidence(t, old, "generation/current", "1 /nix/store/"+strings.Repeat("a", 32)+"-fixture\n")
		}},
		{"unrecognized entry", "legacy generation exists", func(t *testing.T, old string) {
			putLegacyEvidence(t, old, "generation", "unsupported state\n")
		}},
		{"dangling symlink", "legacy generation exists", func(t *testing.T, old string) {
			putLegacyEvidence(t, old, "enabled", "")
			if err := os.Symlink("missing", filepath.Join(old, "generation")); err != nil {
				t.Fatal(err)
			}
		}},
		{"inaccessible", "cannot check legacy generation", func(t *testing.T, old string) {
			if os.Geteuid() == 0 {
				t.Skip("root bypasses directory permissions")
			}
			putLegacyEvidence(t, old, "generation/current", "unreadable state\n")
			if err := os.Chmod(old, 0000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(old, 0700); err != nil {
					t.Error(err)
				}
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			old := filepath.Join(root, "issue-dev")
			tc.setup(t, old)
			var stdout, stderr bytes.Buffer
			e := controller.Engine{State: filepath.Join(root, "issue-dev-managed"), Stdout: &stdout, Stderr: &stderr}
			t.Setenv("ISSUE_DEV_LEGACY_STATE", old)
			if code := managed(t.Context(), e, []string{"generation-status"}); code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("status exit %d, stdout %q, stderr %q (want %q)", code, &stdout, &stderr, tc.want)
			}
		})
	}
}
