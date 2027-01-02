// Package generation coordinates the immutable Home Manager deployment. Its
// state and lock names are independent of the currently installed package.
package generation

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"idd/internal/statedir"
)

const (
	// Schema 1 supports the existing Go journals without rewriting them.
	// A release that changes their compatibility must change this protocol.
	schema       = "1"
	manifest     = "current"
	dispatchLock = "dispatch.lock"
	PollFD       = "ISSUE_DEV_POLL_FD"
)

var (
	ErrBusy       = errors.New("generation busy; retry on the next invocation")
	errSchema     = errors.New("unsupported or invalid generation journal; use a compatible deployment and preserve state")
	errClaim      = errors.New("unresolved generation claim; verify herdr and the job journal before recovery; do not retry or remove state")
	storePath     = regexp.MustCompile(`^/nix/store/[0-9a-z]{32}-[A-Za-z0-9+._?=-]+$`)
	tokenPattern  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func StorePath(path string) bool { return storePath.MatchString(path) }
func Dir(state string) string    { return filepath.Join(state, "generation") }

// Legacy dispatch cannot share an enrolled state directory. Read-only commands
// need not enroll and must not acquire dispatch permissions.
func RequireLegacy(state string) error {
	if _, err := os.Lstat(Dir(state)); !errors.Is(err, os.ErrNotExist) {
		return errors.New("this state requires its immutable generation launcher")
	}
	return nil
}

type Deployment struct {
	State, Root string
	// Pin registers an indirect GC root for Root at the given absolute path.
	Pin func(path string) error
}

func (d Deployment) dir() string { return Dir(d.State) }

func (d Deployment) directory() error {
	info, err := os.Lstat(d.dir())
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("generation not enrolled; follow the one-time drain and enrollment procedure")
	}
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errSchema
	}
	return nil
}

func (d Deployment) Enroll() error {
	// The operator must independently drain legacy dispatchers and queues.
	if _, err := os.Lstat(filepath.Join(d.State, "enabled")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("disable automation and drain the legacy deployment before enrollment")
	}
	if err := os.MkdirAll(d.State, 0700); err != nil {
		return err
	}
	if err := os.Mkdir(d.dir(), 0700); err != nil {
		return err
	}
	parent, err := os.Open(d.State)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := parent.Sync(); err != nil {
		return err
	}
	l, err := d.lifecycle()
	if err != nil {
		return err
	}
	defer l.Close()
	return l.Create(manifest, schema+" "+d.Root+"\n")
}

func (d Deployment) lifecycle() (*statedir.Locked, error) {
	if err := d.directory(); err != nil {
		return nil, err
	}
	l, err := statedir.TryLock(d.dir(), "lifecycle.lock")
	if errors.Is(err, statedir.ErrBusy) {
		return nil, ErrBusy
	}
	return l, err
}

func current(l *statedir.Locked) (string, error) {
	value, err := l.Read(manifest, 4096)
	if err != nil {
		return "", errSchema
	}
	return ParseManifest(value)
}

// ParseManifest validates the existing lifecycle schema without opening locks
// or adopting a generation. The root is private observation data.
func ParseManifest(value string) (string, error) {
	version, root, ok := strings.Cut(strings.TrimSuffix(value, "\n"), " ")
	if !ok || !strings.HasSuffix(value, "\n") || version != schema || !StorePath(root) {
		return "", errSchema
	}
	return root, nil
}

// Dispatch serializes complete polls, and individual manual mutations. A poll
// child borrows the same open file description across exec, not a PID or an
// environment-only permit. Closing either copy does not unlock the other.
func (d Deployment) Dispatch(inherited bool) (*os.File, func(), error) {
	if err := d.directory(); err != nil {
		return nil, nil, err
	}
	if inherited {
		if os.Getenv(PollFD) != "3" {
			return nil, nil, errSchema
		}
		var a syscall.Stat_t
		b, err := os.Lstat(filepath.Join(d.dir(), dispatchLock))
		if syscall.Fstat(3, &a) != nil || err != nil || !b.Mode().IsRegular() {
			return nil, nil, errors.New("missing inherited poll lock")
		}
		stat := b.Sys().(*syscall.Stat_t)
		if a.Dev != stat.Dev || a.Ino != stat.Ino {
			return nil, nil, errors.New("wrong inherited poll lock")
		}
		if err := syscall.Flock(3, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			return nil, nil, err
		}
		syscall.CloseOnExec(3)
		f := os.NewFile(3, "idd poll lock")
		return f, func() { f.Close() }, nil
	}
	l, err := statedir.TryLock(d.dir(), dispatchLock)
	if errors.Is(err, statedir.ErrBusy) {
		return nil, nil, ErrBusy
	}
	if err != nil {
		return nil, nil, err
	}
	return l.LockFile(), func() { l.Close() }, nil
}

type claim struct{ phase, root, key, request string }

func (c claim) encode() string {
	return strings.Join([]string{schema, c.phase, c.root, c.key, c.request}, " ") + "\n"
}

func readClaim(l *statedir.Locked, token string) (claim, error) {
	s, err := l.Read("claim-"+token, 4096)
	p := strings.Split(strings.TrimSuffix(s, "\n"), " ")
	if err != nil || !tokenPattern.MatchString(token) || len(p) != 5 || p[0] != schema || !strings.HasSuffix(s, "\n") ||
		!slices.Contains([]string{"pending", "running", "settled"}, p[1]) || !StorePath(p[2]) || !digestPattern.MatchString(p[3]) || !digestPattern.MatchString(p[4]) {
		return claim{}, errClaim
	}
	return claim{p[1], p[2], p[3], p[4]}, nil
}

func digest(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

func (d Deployment) pinned(token, root string) bool {
	target, err := os.Readlink(filepath.Join(d.dir(), "root-"+token))
	return err == nil && target == root
}

func (d Deployment) clean(l *statedir.Locked, token string) error {
	// The settled receipt survives any interrupted cleanup. Remove it last.
	for _, name := range []string{"root-", "worker-", "claim-"} {
		if err := l.Remove(name + token); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// inspect is called under the lifecycle lock. A missing live lock never
// proves completion; only a durable settled receipt permits cleanup.
func (d Deployment) inspect(l *statedir.Locked, prior, key string) error {
	entries, err := os.ReadDir(d.dir())
	if err != nil {
		return err
	}
	names := make(map[string]bool, len(entries))
	for _, entry := range entries {
		names[entry.Name()] = true
	}
	for _, entry := range entries {
		for _, prefix := range []string{"root-", "worker-"} {
			if token, ok := strings.CutPrefix(entry.Name(), prefix); ok && !names["claim-"+token] {
				return errClaim
			}
		}
	}
	busy := false
	for _, entry := range entries {
		token, ok := strings.CutPrefix(entry.Name(), "claim-")
		if !ok {
			continue
		}
		c, err := readClaim(l, token)
		if err != nil || c.root != prior {
			return errClaim
		}
		if c.phase == "settled" {
			worker, err := statedir.TryLock(d.dir(), "worker-"+token)
			if errors.Is(err, statedir.ErrBusy) {
				return ErrBusy
			}
			if err != nil {
				return errClaim
			}
			if err := worker.Close(); err != nil {
				return err
			}
			if err := d.clean(l, token); err != nil {
				return err
			}
			continue
		}
		if !d.pinned(token, c.root) {
			return errClaim
		}
		if c.phase == "pending" {
			// An unanswered or interrupted herdr submission looks exactly
			// like an ordinary queue delay. Never expire or resubmit it.
			return errors.New("generation awaiting herdr handoff; if it does not start, verify the queue and journal without retrying")
		}
		worker, err := statedir.TryLock(d.dir(), "worker-"+token)
		if err == nil {
			worker.Close()
			return errClaim
		}
		if !errors.Is(err, statedir.ErrBusy) {
			return errClaim
		}
		busy = busy || c.root != d.Root || c.key == key
	}
	if busy {
		return ErrBusy
	}
	return nil
}

// RequireCurrent checks the enrolled launcher without adopting a generation or
// modifying worker claims. Call with the dispatch lock held.
func (d Deployment) RequireCurrent() error {
	l, err := statedir.OpenClaimed(d.dir())
	if err != nil {
		return err
	}
	defer l.Close()
	if root, err := current(l); err != nil || root != d.Root {
		return errSchema
	}
	return nil
}

// Prepare reconciles compatible lifecycle records before any dispatch effect.
// The dispatch lock must already be held; workers do not adopt generations.
func (d Deployment) Prepare(adopt bool) error {
	l, err := d.lifecycle()
	if err != nil {
		return err
	}
	defer l.Close()
	prior, err := current(l)
	if err != nil {
		return err
	}
	if err := d.inspect(l, prior, ""); err != nil {
		return err
	}
	if prior != d.Root {
		if !adopt {
			return errSchema
		}
		return l.Replace(manifest, schema+" "+d.Root+"\n")
	}
	return nil
}

// Queue persists an intent and pins the exact launcher closure before invoking
// herdr. The dispatcher holds its dispatch slot throughout. Recheck permission
// after pinning; a crash or an attempted submission never licenses a retry.
func (d Deployment) Queue(key string, args []string, permitted func() bool, submit func(string) error) error {
	token, err := d.reserve(key, args)
	if err != nil {
		return err
	}
	if !permitted() {
		return d.cancelUnsubmitted(token)
	}
	return submit(token)
}

// Only Queue can settle an intent without a worker, and only when it knows
// submit was never called. Preserve the receipt until ordinary reconciliation.
func (d Deployment) cancelUnsubmitted(token string) error {
	l, err := statedir.Lock(d.dir(), "lifecycle.lock")
	if err != nil {
		return err
	}
	defer l.Close()
	prior, err := current(l)
	if err != nil || prior != d.Root {
		return errSchema
	}
	c, err := readClaim(l, token)
	if err != nil || c.root != prior || c.phase != "pending" {
		return errClaim
	}
	c.phase = "settled"
	return l.Replace("claim-"+token, c.encode())
}

func (d Deployment) reserve(key string, args []string) (string, error) {
	l, err := d.lifecycle()
	if err != nil {
		return "", err
	}
	defer l.Close()
	prior, err := current(l)
	if err != nil || d.Root != prior {
		return "", errSchema
	}
	key = digest(key)
	if err := d.inspect(l, prior, key); err != nil {
		return "", err
	}
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(entropy[:])
	c := claim{"pending", d.Root, key, digest(strings.Join(args, "\x00"))}
	path := filepath.Join(d.dir(), "root-"+token)
	if err := l.Create("claim-"+token, c.encode()); err != nil {
		return "", err
	}
	if err := d.Pin(path); err != nil || !d.pinned(token, d.Root) {
		pinErr := errors.Join(errors.New("generation GC root not confirmed; no worker submitted"), err)
		c.phase = "settled"
		if settleErr := l.Replace("claim-"+token, c.encode()); settleErr != nil {
			return "", errors.Join(pinErr, fmt.Errorf("settling unsubmitted intent: %w; preserve state for recovery", settleErr))
		}
		return "", pinErr
	}
	return token, nil
}

// Start authenticates an exact queued request and holds its lifetime lock until
// the caller has joined the worker and completed its result reconciliation.
func (d Deployment) Start(token string, args []string) (func(bool) error, error) {
	if !tokenPattern.MatchString(token) {
		return nil, errClaim
	}
	if err := d.directory(); err != nil {
		return nil, err
	}
	l, err := statedir.Lock(d.dir(), "lifecycle.lock")
	if err != nil {
		return nil, err
	}
	defer l.Close()
	prior, err := current(l)
	if err != nil || prior != d.Root {
		return nil, errSchema
	}
	c, err := readClaim(l, token)
	// A replay after cleanup cannot create a new intent.
	if err != nil || c.phase != "pending" || c.root != prior || !d.pinned(token, c.root) || c.request != digest(strings.Join(args, "\x00")) {
		return nil, errClaim
	}
	worker, err := statedir.TryLock(d.dir(), "worker-"+token)
	if err != nil {
		return nil, err
	}
	c.phase = "running"
	if err := l.Replace("claim-"+token, c.encode()); err != nil {
		worker.Close()
		return nil, err
	}
	return func(settled bool) error {
		defer worker.Close()
		if !settled {
			return errClaim
		}
		// Only this worker can move running to settled. The pinned worker
		// lock prevents a dispatcher from adopting a different generation.
		c.phase = "settled"
		return worker.Replace("claim-"+token, c.encode())
	}, nil
}

// Status can be used with automation disabled and never changes files or
// acquires a permission to dispatch. Its view may race lifecycle updates.
func (d Deployment) Status() (string, error) {
	if err := d.directory(); err != nil {
		return "", err
	}
	l, err := statedir.OpenClaimed(d.dir())
	if err != nil {
		return "", err
	}
	defer l.Close()
	root, err := current(l)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(d.dir())
	if err != nil {
		return "", err
	}
	counts := map[string]int{}
	for _, entry := range entries {
		if token, ok := strings.CutPrefix(entry.Name(), "claim-"); ok {
			c, err := readClaim(l, token)
			if err != nil || c.root != root {
				return "", errClaim
			}
			counts[c.phase]++
		}
	}
	return fmt.Sprintf("schema %s generation %s: pending=%d running=%d settled=%d", schema, root, counts["pending"], counts["running"], counts["settled"]), nil
}
