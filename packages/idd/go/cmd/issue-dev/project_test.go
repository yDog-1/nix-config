package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"idd/internal/controller"
)

func TestProjectSyncCredentialBoundary(t *testing.T) {
	root := t.TempDir()
	var output, diagnostic strings.Builder
	e := controller.Engine{State: root, Config: root, Stdout: &output, Stderr: &diagnostic}
	path := filepath.Join(root, "project.json")
	write := func(name, data string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	config := func(enabled bool, setting string) {
		t.Helper()
		write("project.json", fmt.Sprintf(`{"version":1,"enabled":%t,%s"project_owner":"yDog-1","project_id":"board","repositories":["yDog-1/nix-config"],"include":["backlog"],"status_field_id":"field","status_options":{"backlog":"option"}}`, enabled, setting), 0600)
	}
	run := func(args ...string) int {
		output.Reset()
		diagnostic.Reset()
		return projectSync(context.Background(), e, append([]string{path}, args...))
	}
	t.Setenv("ISSUE_DEV_LEGACY_STATE", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("IDD_PROJECT_READ_TOKEN_FILE", "")
	if code := run(); code != 0 || diagnostic.Len()+output.Len() != 0 {
		t.Fatalf("absent config did not no-op: %s", &diagnostic)
	}
	config(false, "")
	if code := run(); code != 0 || diagnostic.Len()+output.Len() != 0 {
		t.Fatalf("disabled config did not no-op: %s", &diagnostic)
	}
	config(true, `"dry_run":false,`)
	if code := run(); code != 1 || !strings.Contains(diagnostic.String(), "no isolated Project writer") {
		t.Fatalf("missing isolation accepted: %s", &diagnostic)
	}
	// Private file mode and systemd-style credential delivery do not isolate
	// the same Unix account that owns the original and runs the worker.
	write("project-read-token", "fixture-token\n", 0600)
	t.Setenv("CREDENTIALS_DIRECTORY", root)
	if code := run("--show-plan"); code != 1 || !strings.Contains(diagnostic.String(), "no isolated Project writer") {
		t.Fatalf("same-account credential changed write policy: %s", &diagnostic)
	}
	t.Setenv("IDD_PROJECT_READ_TOKEN_FILE", filepath.Join(root, "project-read-token"))
	if code := run(); code != 1 || !strings.Contains(diagnostic.String(), "no isolated Project writer") {
		t.Fatalf("manual credential changed write policy: %s", &diagnostic)
	}
	write("repos", "yDog-1/nix-config\n", 0600)
	config(true, "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("IDD_PROJECT_READ_TOKEN_FILE", "")
	// The old write-capable path is not part of the planning credential path.
	t.Setenv("IDD_PROJECT_TOKEN_FILE", filepath.Join(root, "project-token"))
	write("project-token", "legacy-fixture-token\n", 0600)
	if code := run(); code != 1 || !strings.Contains(diagnostic.String(), "read-only Project credential missing or unreadable") {
		t.Fatalf("plan used the old credential path: %s", &diagnostic)
	}
	loose := filepath.Join(root, "read-token-too-open")
	write(filepath.Base(loose), "fixture-token\n", 0644)
	if err := os.Chmod(loose, 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IDD_PROJECT_READ_TOKEN_FILE", loose)
	if code := run(); code != 1 || !strings.Contains(diagnostic.String(), "read-only Project credential missing or unreadable") {
		t.Fatalf("plan read a non-private credential file: %s", &diagnostic)
	}
}
