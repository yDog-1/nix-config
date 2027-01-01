package main

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestWorkerResourceLimits(t *testing.T) {
	const child = "IDD_TEST_WORKER_LIMITS_CHILD"
	if os.Getenv(child) != "1" {
		// Apply hard limits only in a disposable child of the test binary.
		cmd := exec.Command(os.Args[0], "-test.run=^TestWorkerResourceLimits$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1", "GOMAXPROCS=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("worker hard limits: %v\n%s", err, out)
		}
		t.Logf("resource-limit child verified the worker's hard limits:\n%s", out)
		return
	}
	if !limitResources() {
		t.Fatal("worker resource setup failed")
	}
	for _, limit := range []struct {
		name     string
		resource int
		ceiling  uint64
	}{
		{"CPU", syscall.RLIMIT_CPU, 1},
		{"address space", syscall.RLIMIT_AS, 1 << 30},
		{"file descriptors", syscall.RLIMIT_NOFILE, 16},
		{"core files", syscall.RLIMIT_CORE, 0},
		{"file size", syscall.RLIMIT_FSIZE, 0},
	} {
		var r syscall.Rlimit
		if err := syscall.Getrlimit(limit.resource, &r); err != nil || r.Cur > r.Max || r.Max > limit.ceiling {
			t.Fatalf("%s limit = %+v, error = %v, ceiling = %d", limit.name, r, err, limit.ceiling)
		}
		t.Logf("%s hard limit: %d", limit.name, r.Max)
	}
	// The kernel must reject raising a limit after the worker drops it.
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: 17, Max: 17}); err != syscall.EPERM {
		t.Fatalf("raising the descriptor limit was not denied: %v", err)
	}
}
