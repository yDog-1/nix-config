package journal

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func openJob(t *testing.T, dir string) *LockedJob {
	t.Helper()
	job, err := OpenLockedJob(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := job.Close(); err != nil {
			t.Error(err)
		}
	})
	return job
}

func TestReplaceSupportedJournal(t *testing.T) {
	dir := t.TempDir()
	job := openJob(t, dir)
	if _, err := job.ReadInitial(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing journal: %v", err)
	}
	path := filepath.Join(dir, InitialName())
	const old = "1 started\n"
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	previous, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer previous.Close()
	const next = "1 blocked worker-interrupted 11111111111111111111111111111111 - 0 - - ordinary\n"
	if err := job.WriteInitial(next); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, len(old))
	if _, err := previous.Read(data); err != nil || string(data) != old {
		t.Fatalf("open reader of old inode got %q, %v", data, err)
	}
	record, err := job.ReadInitial()
	if err != nil || record.Raw != next || record.Reason != WorkerInterrupted {
		t.Fatalf("journal after replacement: %+v, %v", record, err)
	}
	paths, err := os.ReadDir(dir)
	if err != nil || len(paths) != 2 {
		t.Fatalf("expected only the journal and lock after replacement; got %v, %v", paths, err)
	}
	if info, err := paths[0].Info(); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("replacement isn't private: %v, %v", info, err)
	}
}

func TestUnsupportedJournalIsNotOverwritten(t *testing.T) {
	dir := t.TempDir()
	job := openJob(t, dir)
	path := filepath.Join(dir, InitialName())
	future := []byte("1 future-format nonsense\n")
	if err := os.WriteFile(path, future, 0600); err != nil {
		t.Fatal(err)
	}
	if err := job.WriteInitial("0 started\n"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("overwrite of unknown record: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, future) {
		t.Fatalf("unknown journal changed: %q, %v", data, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("unsupported input made a partial write: %v, %v", entries, err)
	}
}

func TestDanglingJournalIsNotMissing(t *testing.T) {
	dir := t.TempDir()
	job := openJob(t, dir)
	path := filepath.Join(dir, InitialName())
	if err := os.Symlink("lost-record", path); err != nil {
		t.Fatal(err)
	}
	if err := job.WriteInitial("0 started\n"); err == nil {
		t.Fatal("overwrote dangling symlink")
	}
	if dest, err := os.Readlink(path); err != nil || dest != "lost-record" {
		t.Fatalf("journal symlink changed: %q, %v", dest, err)
	}
}

func TestLockInteroperatesWithFlock(t *testing.T) {
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("util-linux flock is not in PATH")
	}
	dir := t.TempDir()
	job, err := OpenLockedJob(dir)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			job.Close()
		}
	})
	if other, err := OpenLockedJob(dir); !errors.Is(err, ErrBusy) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("second Go lock: %v", err)
	}
	try := func() error {
		return exec.Command(flock, "-n", "-E", "73", filepath.Join(dir, "lock"), "true").Run()
	}
	var exit *exec.ExitError
	if err := try(); !errors.As(err, &exit) || exit.ExitCode() != 73 {
		t.Fatalf("external flock should contend: %v", err)
	}
	if err := job.Close(); err != nil {
		t.Fatal(err)
	}
	closed = true
	if err := try(); err != nil {
		t.Fatalf("external flock could not acquire released lock: %v", err)
	}
}
