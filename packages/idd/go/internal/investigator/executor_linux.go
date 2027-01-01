// Package investigator runs the synthetic model in a disposable sandbox. It
// has no repository, credential, or IDD state access of its own.
package investigator

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

const (
	SyntheticModel   = "synthetic-echo-v1"
	verificationMode = "verification-v1"
	MaxSnapshot      = 64 << 10
	MaxOutput        = 4 << 10
	wallLimit        = 2 * time.Second
)

var (
	ErrUnavailable = errors.New("investigation sandbox unavailable")
	ErrSnapshot    = errors.New("investigation snapshot does not match approval")
)

// Approval is trusted, out-of-band configuration for exactly one issue and
// immutable snapshot projection. It must not be built from issue/model text.
// Revision names the source commit; Digest pins the exact projected bytes.
type Approval struct {
	Repo     string
	Issue    int64
	Revision string
	Digest   [sha256.Size]byte
}

// Backend paths are trusted deployment inputs, not environment variables or
// model-selected commands. The worker must be the static investigator worker
// from this build. No live model adapter is supported.
type Backend struct {
	Bubblewrap, Worker string
	Model              string
}

type Result struct {
	JobID string
	Input Approval
	Text  string
}

func (b Backend) Run(ctx context.Context, pin Approval, snapshot string) (Result, error) {
	if b.Model != SyntheticModel && b.Model != SyntheticReportModel {
		return Result{}, ErrUnavailable
	}
	return b.execute(ctx, pin, snapshot, "investigation-")
}

// RunVerification selects only the compiled verification entry point. It
// shares the sandbox, not model selection or investigation admission.
func (b Backend) RunVerification(ctx context.Context, pin Approval, snapshot string) (Result, error) {
	if b.Model != "" {
		return Result{}, ErrUnavailable
	}
	b.Model = verificationMode
	return b.execute(ctx, pin, snapshot, "verification-")
}

func (b Backend) execute(ctx context.Context, pin Approval, snapshot, prefix string) (Result, error) {
	if runtime.GOARCH != "amd64" || os.Geteuid() == 0 || !trustedExecutable(b.Bubblewrap) || !trustedExecutable(b.Worker) {
		return Result{}, ErrUnavailable
	}
	if !pin.Matches(snapshot) {
		return Result{}, ErrSnapshot
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return Result{}, ErrUnavailable
	}
	out, err := b.run(ctx, snapshot)
	if err != nil {
		return Result{}, err
	}
	return Result{JobID: prefix + hex.EncodeToString(nonce[:]), Input: pin, Text: out}, nil
}

func (pin Approval) Matches(snapshot string) bool {
	return validRevision(pin.Revision) && pin.Digest != [sha256.Size]byte{} &&
		len(snapshot) <= MaxSnapshot && sha256.Sum256([]byte(snapshot)) == pin.Digest
}

func validRevision(rev string) bool {
	if len(rev) != 40 && len(rev) != 64 {
		return false
	}
	_, err := hex.DecodeString(rev)
	return err == nil && rev == strings.ToLower(rev) && strings.Trim(rev, "0") != ""
}

func trustedExecutable(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	st, err := os.Lstat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0111 != 0 &&
		st.Mode().Perm()&0022 == 0 && st.Mode()&(os.ModeSetuid|os.ModeSetgid) == 0
}

func (b Backend) run(ctx context.Context, snapshot string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, wallLimit)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	filter, err := sandboxFilter()
	if err != nil {
		return "", ErrUnavailable
	}
	defer filter.Close()
	args := []string{
		"--unshare-user", "--unshare-pid", "--unshare-net", "--unshare-ipc", "--unshare-uts", "--unshare-cgroup",
		"--disable-userns", "--cap-drop", "ALL", "--die-with-parent",
		"--clearenv", "--setenv", "GOMAXPROCS", "1", "--setenv", "GOMEMLIMIT", "32MiB",
		"--ro-bind", b.Worker, "/worker", "--remount-ro", "/", "--chdir", "/", "--seccomp", "3", "--", "/worker"}
	switch b.Model {
	case SyntheticReportModel:
		args = append(args, "report-v1")
	case verificationMode:
		args = append(args, verificationMode)
	}
	cmd := exec.CommandContext(ctx, b.Bubblewrap, args...)
	// No parent environment, cwd, terminal, or inherited application FDs.
	cmd.Env = []string{}
	cmd.Dir = "/"
	// Start the whole launch in a dedicated session before bwrap forks.
	// Killing only its monitor can miss descendants during setup, before
	// bwrap arms parent-death handling in its PID namespace leader.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.ExtraFiles = []*os.File{filter}
	cmd.Stdin = strings.NewReader(snapshot)
	var stdout boundedOutput
	cmd.Stdout = &stdout
	cmd.WaitDelay = 250 * time.Millisecond
	// stderr is discarded; even a failing sandbox cannot inject diagnostics.
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return stdout.buf.String(), nil
}

type boundedOutput struct{ buf bytes.Buffer }

func (b *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > MaxOutput-b.buf.Len() {
		return 0, errors.New("investigation output exceeds limit")
	}
	return b.buf.Write(p)
}

// The network namespace removes host networking; also deny socket creation
// (including families not scoped by that namespace) and io_uring operations.
// Prevent leaving the launcher's process group and reject other syscall ABIs.
func sandboxFilter() (*os.File, error) {
	const (
		load            = 0x20
		eq              = 0x15
		ge              = 0x35
		ret             = 0x06
		auditArchX86_64 = 0xc000003e
		killProcess     = 0x80000000
		deny            = 0x00050000 | uint32(syscall.EPERM)
		allow           = 0x7fff0000
		ioUringSetup    = 425
		ioUringEnter    = 426
		ioUringRegister = 427
	)
	program := []syscall.SockFilter{
		{Code: load, K: 4}, // seccomp_data.arch
		{Code: eq, Jt: 1, K: auditArchX86_64},
		{Code: ret, K: killProcess},
		{Code: load, K: 0},               // seccomp_data.nr
		{Code: ge, Jf: 1, K: 0x40000000}, // x32 syscall bit
		{Code: ret, K: killProcess},
	}
	for _, nr := range []uint32{syscall.SYS_SOCKET, syscall.SYS_SOCKETPAIR, syscall.SYS_SETSID, syscall.SYS_SETPGID, ioUringSetup, ioUringEnter, ioUringRegister} {
		program = append(program, syscall.SockFilter{Code: eq, Jf: 1, K: nr}, syscall.SockFilter{Code: ret, K: deny})
	}
	program = append(program, syscall.SockFilter{Code: ret, K: allow})
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	// The fixed filter fits in a single pipe write before bwrap starts.
	err = binary.Write(w, binary.LittleEndian, program)
	closeErr := w.Close()
	if err != nil || closeErr != nil {
		r.Close()
		return nil, errors.Join(err, closeErr)
	}
	return r, nil
}
