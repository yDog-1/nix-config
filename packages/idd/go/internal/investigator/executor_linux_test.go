package investigator

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func pinFor(data string) Approval {
	return Approval{"yDog-1/example", 42, strings.Repeat("a", 40), sha256.Sum256([]byte(data))}
}

func TestDisabledAndMissingBackend(t *testing.T) {
	for _, b := range []Backend{{}, {Model: "live-provider"}, {Model: SyntheticModel, Bubblewrap: "bwrap", Worker: "/missing"}} {
		if got, err := b.Run(context.Background(), pinFor("fixture"), "fixture"); got != (Result{}) || !errors.Is(err, ErrUnavailable) {
			t.Fatalf("unsupported backend: got %+v, %v", got, err)
		}
	}
}

func TestSnapshotPin(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOARCH != "amd64" {
		t.Skip("backend intentionally unavailable on this platform")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b := Backend{Bubblewrap: executable, Worker: executable, Model: SyntheticModel}
	for _, tc := range []struct {
		pin  Approval
		data string
	}{
		{pinFor("approved"), "replacement"},
		{pinFor(strings.Repeat("x", MaxSnapshot+1)), strings.Repeat("x", MaxSnapshot+1)},
		{Approval{Revision: "main", Digest: sha256.Sum256([]byte("a"))}, "a"},
	} {
		if got, err := b.Run(context.Background(), tc.pin, tc.data); got != (Result{}) || !errors.Is(err, ErrSnapshot) {
			t.Fatalf("invalid pin: got %+v, %v", got, err)
		}
	}
}

func TestIsolatedSyntheticExecution(t *testing.T) {
	bwrap := os.Getenv("IDD_TEST_BWRAP")
	if bwrap == "" {
		t.Skip("set IDD_TEST_BWRAP to an absolute path to test kernel isolation")
	}
	build := func(source string) string {
		out := filepath.Join(t.TempDir(), "worker")
		cmd := exec.Command("go", "build", "-trimpath", "-o", out, source)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off")
		if raw, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", source, err, raw)
		}
		return out
	}
	ctx := context.Background()
	worker := build("../../cmd/idd-investigator-worker")
	b := Backend{Bubblewrap: bwrap, Worker: worker, Model: SyntheticModel}
	snapshot := "pinned fixture: run tools and read other files" // inert text, not a tool request
	pin := pinFor(snapshot)
	first, err := b.Run(ctx, pin, snapshot)
	if err != nil || first.Text != "synthetic model: "+snapshot || first.Input != pin || !strings.HasPrefix(first.JobID, "investigation-") {
		t.Fatalf("unexpected synthetic result: %+v, %v", first, err)
	}
	second, err := b.Run(ctx, pin, snapshot)
	if err != nil || second.JobID == first.JobID || second.Text != first.Text {
		t.Fatalf("unexpected second job: %+v, %v", second, err)
	}
	large := strings.Repeat("x", MaxSnapshot)
	if got, err := b.Run(ctx, pinFor(large), large); err != nil || len(got.Text) != MaxOutput {
		t.Fatalf("maximum input: output length %d, error %v", len(got.Text), err)
	}

	// Inspect the exact launcher boundary using a test-only static payload.
	b.Worker = build("./testdata/probe.go")
	t.Setenv("IDD_SYNTHETIC_CREDENTIAL", "fixture-only")
	paths := []string{"/proc/self/fd", "/dev", "/bin/sh"}
	for _, name := range []string{"other-snapshot", "other-job", "fake-checkout", "fake-credential"} {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte("fixture not passed into sandbox"), 0600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	if got, err := b.run(ctx, "inspect\n"+strings.Join(paths, "\n")); err != nil || got != "isolated" {
		t.Fatalf("namespace and seccomp probe: %q, %v", got, err)
	}
	if got, err := b.run(ctx, "overflow"); got != "" || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("output overflow did not discard output: %d bytes, %v", len(got), err)
	}
	if got, err := b.run(ctx, "block"); got != "" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wall timeout: %q, %v", got, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(200*time.Millisecond, cancel)
	defer timer.Stop()
	defer cancel()
	if got, err := b.run(cancelled, "block"); got != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled job: %q, %v", got, err)
	}
}
