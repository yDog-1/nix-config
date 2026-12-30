// Package command runs bounded external adapters without invoking a shell
// to interpret argument values.
package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const maxOutput = 8 * 1024 * 1024

type output struct{ buf bytes.Buffer }

func (o *output) Write(data []byte) (int, error) {
	if len(data) > maxOutput-o.buf.Len() {
		return 0, errors.New("adapter output exceeds limit")
	}
	return o.buf.Write(data)
}

// Run limits the child and its normal descendants to the given operation
// context. The timeout adapter inside some integrations uses --foreground so
// its subprocess stays in this group. Commands with detached descendants are
// not suitable for this runner.
func Run(ctx context.Context, name string, args ...string) (string, error) {
	return Capture(ctx, nil, name, args...)
}

func Capture(ctx context.Context, stdin io.Reader, name string, args ...string) (string, error) {
	cmd := Process(ctx, name, args...)
	cmd.Stdin = stdin
	var stdout output
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return strings.TrimRight(stdout.buf.String(), "\n"), nil
}

func CaptureDiagnostics(ctx context.Context, name string, args ...string) (string, error) {
	cmd := Process(ctx, name, args...)
	var stdout, stderr output
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if diagnostic := strings.TrimRight(stderr.buf.String(), "\n"); diagnostic != "" {
			return "", fmt.Errorf("%w: %s", err, diagnostic)
		}
		return "", err
	}
	return strings.TrimRight(stdout.buf.String(), "\n"), nil
}

func Process(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = environment(os.Environ())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	return cmd
}

func environment(parent []string) []string {
	res := make([]string, 0, len(parent)+3)
	for _, entry := range parent {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "BASH_FUNC_") {
			continue
		}
		switch key {
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_REPO", "GH_DEBUG", "GH_HOST", "GH_PROMPT_DISABLED",
			"GIT_TERMINAL_PROMPT", "GIT_TRACE", "GIT_TRACE_CURL", "GIT_CURL_VERBOSE", "BASH_ENV", "ENV":
			continue
		}
		res = append(res, entry)
	}
	return append(res, "GH_HOST=github.com", "GH_PROMPT_DISABLED=1", "GIT_TERMINAL_PROMPT=0")
}
