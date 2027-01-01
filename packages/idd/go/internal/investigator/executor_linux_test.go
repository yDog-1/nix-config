package investigator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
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
		t.Skip("run the disposable investigation VM check for kernel isolation")
	}
	ctx := context.Background()
	worker, probe := os.Getenv("IDD_TEST_WORKER"), os.Getenv("IDD_TEST_PROBE")
	if !trustedExecutable(worker) || !trustedExecutable(probe) {
		t.Fatal("the isolated check requires a trusted worker and test probe")
	}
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
	t.Log("pinned inputs and separate job IDs verified; maximum input produced bounded output")
	b.Worker = probe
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
	t.Log("sandbox denied host files, writes, credentials and socket creation")
	if got, err := b.run(ctx, "overflow"); got != "" || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("output overflow did not discard output: %d bytes, %v", len(got), err)
	}
	t.Log("excess model output was discarded")
	if got, err := b.run(ctx, "block"); got != "" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wall timeout: %q, %v", got, err)
	}
	t.Log("blocked worker hit the wall deadline")
	t.Run("cancel-and-reap", func(t *testing.T) { assertCancellationCleanup(t, b) })
}

func assertCancellationCleanup(t *testing.T, b Backend) {
	t.Helper()
	// Observe the namespace leader from outside the sandbox. Keep bwrap
	// blocked just after reporting it, before the child can finish setup
	// and arm its parent-death signal. Neither FD is passed to the model.
	dir := t.TempDir()
	fifo := filepath.Join(dir, "info")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(dir, "setup-gate")
	if err := syscall.Mkfifo(gate, 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer info.Close()
	if err := info.SetReadDeadline(time.Now().Add(wallLimit)); err != nil {
		t.Fatal(err)
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	wrapper := filepath.Join(dir, "bwrap-info")
	script := "#!" + bash + "\nexec " + quote(b.Bubblewrap) + " --info-fd 4 --block-fd 5 \"$@\" 4>" + quote(fifo) + " 5<>" + quote(gate) + "\n"
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	b.Bubblewrap = wrapper
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		out, err := b.run(ctx, "block")
		if out != "" {
			err = errors.New("cancelled job returned output")
		}
		done <- err
	}()
	var launched struct {
		PID int `json:"child-pid"`
	}
	if err := json.NewDecoder(info).Decode(&launched); err != nil || launched.PID <= 1 {
		t.Fatalf("sandbox did not start: %+v, %v", launched, err)
	}
	const pidfdOpen = 434 // x86-64 Linux
	pidfd, _, errno := syscall.Syscall(pidfdOpen, uintptr(launched.PID), 0, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	defer syscall.Close(int(pidfd))
	ep, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(ep)
	if err := syscall.EpollCtl(ep, syscall.EPOLL_CTL_ADD, int(pidfd), &syscall.EpollEvent{Events: syscall.EPOLLIN}); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("running job did not return cancellation: %v", err)
	}
	// PID namespace teardown kills every member when its leader exits.
	// Readiness on the pidfd identifies the original process even on PID reuse.
	n, err := syscall.EpollWait(ep, make([]syscall.EpollEvent, 1), 1000)
	if err != nil || n != 1 {
		t.Fatalf("cancelled PID namespace leader did not exit: %d, %v", n, err)
	}
	t.Log("cancelled during sandbox setup and observed PID namespace leader exit")
}
