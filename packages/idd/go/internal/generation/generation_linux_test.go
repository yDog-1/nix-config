package generation

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	rootA = "/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-idd-A"
	rootB = "/nix/store/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-idd-B"
)

var request = []string{"run", "issue", "yDog-1/widget", "5"}

func permit() bool { return true }

func deployments(t *testing.T) (Deployment, Deployment) {
	t.Helper()
	state := t.TempDir()
	a := Deployment{State: state, Root: rootA, Pin: func(path string) error { return os.Symlink(rootA, path) }}
	b := Deployment{State: state, Root: rootB, Pin: func(path string) error { return os.Symlink(rootB, path) }}
	check(t, a.Enroll())
	return a, b
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func statusContains(t *testing.T, d Deployment, parts ...string) {
	t.Helper()
	status, err := d.Status()
	check(t, err)
	for _, part := range parts {
		if !strings.Contains(status, part) {
			t.Fatalf("status %q missing %q", status, part)
		}
	}
}

func TestHandoverAndRollback(t *testing.T) {
	a, b := deployments(t)
	history := filepath.Join(a.State, "existing-job")
	check(t, os.WriteFile(history, []byte("3 blocked manual-required\n"), 0600))
	result := filepath.Join(a.State, "final-result")
	var aToken, bToken string
	var starts int
	poll := func(d Deployment, key string, capture *string) error {
		_, closeLock, err := d.Dispatch(false)
		if err != nil {
			return err
		}
		defer closeLock()
		if err := d.Prepare(true); err != nil {
			return err
		}
		return d.Queue(key, request, permit, func(token string) error { *capture = token; starts++; return nil })
	}
	check(t, poll(a, "first", &aToken))
	if err := poll(b, "second", &bToken); err == nil || !strings.Contains(err.Error(), "awaiting herdr") {
		t.Fatalf("activation during queued handoff: %v", err)
	}
	if _, err := b.Start(aToken, request); err == nil {
		t.Fatal("wrong generation consumed the request")
	}
	if _, err := a.Start(aToken, append(request, "different")); err == nil {
		t.Fatal("different argv consumed the request")
	}
	finish, err := a.Start(aToken, request)
	check(t, err)
	// The fixture worker has exited Pi but has not yet recorded a result.
	// Hold its lifetime lock across that arbitrary finalization delay.
	if err := poll(b, "second", &bToken); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected active A: %v", err)
	}
	check(t, a.Prepare(true)) // Rollback before B ever updates the manifest.
	statusContains(t, b, rootA, "running=1")
	if !a.pinned(aToken, rootA) || starts != 1 {
		t.Fatal("activation lost the root or started B early")
	}
	if _, err := os.Stat(result); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected result: %v", err)
	}
	check(t, os.WriteFile(result, []byte("A result from its immutable snapshot\n"), 0600))
	check(t, finish(true))
	check(t, poll(b, "second", &bToken))
	if err := poll(b, "second", &bToken); err == nil {
		t.Fatal("second poll admitted a duplicate")
	}
	if starts != 2 || a.pinned(aToken, rootA) || !b.pinned(bToken, rootB) {
		t.Fatal("incorrect starts or GC root lifecycle")
	}
	finish, err = b.Start(bToken, request)
	check(t, err)
	if err := a.Prepare(true); !errors.Is(err, ErrBusy) {
		t.Fatalf("rollback did not wait for updated B state: %v", err)
	}
	check(t, finish(true))
	check(t, a.Prepare(true))
	statusContains(t, b, rootA, "running=0", "settled=0")
	if b.pinned(bToken, rootB) {
		t.Fatal("settled B root leaked")
	}
	if _, err := a.Start(aToken, request); err == nil {
		t.Fatal("cleaned request replayed")
	}
	before, err := os.ReadFile(history)
	check(t, err)
	aResult, err := os.ReadFile(result)
	check(t, err)
	if string(before) != "3 blocked manual-required\n" || string(aResult) != "A result from its immutable snapshot\n" {
		t.Fatal("handover changed existing history")
	}
}

func TestAmbiguousAndIncompatibleState(t *testing.T) {
	for _, scenario := range []string{"lost submission response", "worker crash", "missing GC root", "invalid claim", "unknown schema", "invalid manifest"} {
		t.Run(scenario, func(t *testing.T) {
			a, b := deployments(t)
			var token string
			queueErr := a.Queue("key", request, permit, func(id string) error {
				token = id
				if !a.pinned(token, rootA) {
					t.Fatal("submission before pin")
				}
				if scenario == "lost submission response" {
					return errors.New("interrupted after external submission")
				}
				return nil
			})
			if scenario != "lost submission response" {
				check(t, queueErr)
			}
			receipt := filepath.Join(a.dir(), "claim-"+token)
			switch scenario {
			case "worker crash":
				finish, err := a.Start(token, request)
				check(t, err)
				if err := finish(false); !errors.Is(err, errClaim) {
					t.Fatal(err)
				}
			case "invalid claim":
				check(t, os.WriteFile(receipt, []byte("1 running bogus\n"), 0600))
			case "missing GC root":
				check(t, os.Remove(filepath.Join(a.dir(), "root-"+token)))
			case "unknown schema":
				check(t, os.WriteFile(filepath.Join(a.dir(), manifest), []byte("2 "+rootA+"\n"), 0600))
			case "invalid manifest":
				check(t, os.Remove(filepath.Join(a.dir(), manifest)))
				check(t, os.Symlink("missing", filepath.Join(a.dir(), manifest)))
			}
			if token != "" {
				stale := time.Unix(1, 0)
				check(t, os.Chtimes(receipt, stale, stale))
			}
			if err := b.Prepare(true); err == nil || errors.Is(err, ErrBusy) {
				t.Fatalf("unsafe adoption: %v", err)
			}
			if err := a.Queue("other", request, permit, func(string) error { t.Fatal("ambiguous work was bypassed"); return nil }); err == nil {
				t.Fatal("ambiguous work allowed another admission")
			}
		})
	}
}

func TestFailedPinAllowsNextPoll(t *testing.T) {
	for _, scenario := range []string{"deadline before root", "deadline after root", "unconfirmed root"} {
		t.Run(scenario, func(t *testing.T) {
			a, _ := deployments(t)
			var root string
			a.Pin = func(path string) error {
				root = path
				if scenario == "deadline after root" {
					check(t, os.Symlink(rootA, path))
				}
				if scenario == "unconfirmed root" {
					return nil
				}
				return context.DeadlineExceeded
			}
			attempts := 0
			err := a.Queue("key", request, permit, func(string) error { attempts++; return nil })
			if err == nil || !strings.Contains(err.Error(), "GC root not confirmed") || attempts != 0 {
				t.Fatalf("failed pin: error=%v submissions=%d", err, attempts)
			}
			if scenario != "unconfirmed root" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("pin error lost: %v", err)
			}
			statusContains(t, a, "settled=1", "pending=0")
			check(t, a.Prepare(true))
			if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("partial root not cleaned: %v", err)
			}
			a.Pin = func(path string) error { return os.Symlink(rootA, path) }
			check(t, a.Queue("key", request, permit, func(string) error { attempts++; return nil }))
			if attempts != 1 {
				t.Fatalf("next poll submissions=%d", attempts)
			}
		})
	}
}

func TestStopAfterPinPreventsSubmission(t *testing.T) {
	a, _ := deployments(t)
	attempts := 0
	check(t, a.Queue("key", request, func() bool { return false }, func(string) error { attempts++; return nil }))
	if attempts != 0 {
		t.Fatalf("submission after stop: %d", attempts)
	}
	statusContains(t, a, "settled=1")
	check(t, a.Prepare(true))
	statusContains(t, a, "settled=0")
}

func TestDispatchLockAcrossExec(t *testing.T) {
	if state := os.Getenv("IDD_TEST_POLL_STATE"); state != "" {
		d := Deployment{State: state, Root: rootA}
		_, closeLock, err := d.Dispatch(true)
		check(t, err)
		defer closeLock()
		_, _, err = d.Dispatch(false)
		if !errors.Is(err, ErrBusy) {
			t.Fatalf("inherited dispatch lock lost: %v", err)
		}
		return
	}
	a, b := deployments(t)
	file, closeLock, err := a.Dispatch(false)
	check(t, err)
	defer closeLock()
	if _, _, err := b.Dispatch(false); !errors.Is(err, ErrBusy) {
		t.Fatalf("two dispatchers: %v", err)
	}
	// Pass across both a shell and a Go exec (as ghron does).
	cmd := exec.Command("sh", "-c", `exec "$@"`, "sh", os.Args[0], "-test.run=^TestDispatchLockAcrossExec$")
	cmd.ExtraFiles = []*os.File{file}
	cmd.Env = append(os.Environ(), "IDD_TEST_POLL_STATE="+a.State, PollFD+"=3")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("poll hook %v: %s", err, out)
	}
	if _, _, err := b.Dispatch(false); !errors.Is(err, ErrBusy) {
		t.Fatalf("child closed parent's lock: %v", err)
	}
}

func TestEnrollmentAndReadOnlyStatus(t *testing.T) {
	d := Deployment{State: t.TempDir(), Root: rootA}
	check(t, RequireLegacy(d.State))
	enabled := filepath.Join(d.State, "enabled")
	check(t, os.WriteFile(enabled, nil, 0600))
	if err := d.Enroll(); err == nil {
		t.Fatal("enrolled while enabled")
	}
	if _, err := d.Status(); err == nil {
		t.Fatal("status initialized the generation")
	}
	check(t, os.Remove(enabled))
	check(t, d.Enroll())
	if err := d.Enroll(); err == nil {
		t.Fatal("re-enrollment reset the state")
	}
	if err := RequireLegacy(d.State); err == nil {
		t.Fatal("mutable launcher can bypass lifecycle")
	}
	statusContains(t, d, rootA)
	if _, err := os.Stat(filepath.Join(d.dir(), dispatchLock)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("status acquired a dispatch slot: %v", err)
	}
}
