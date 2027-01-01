// idd-investigator-worker is a static payload for the investigation sandbox.
// It does not discover or open any paths and has no provider or tool client.
package main

import (
	"io"
	"os"
	"runtime/debug"
	"syscall"

	"idd/internal/investigator"
	"idd/internal/verification"
)

func main() {
	adapter := syntheticEcho
	switch {
	case len(os.Args) == 1:
	case len(os.Args) == 2 && os.Args[1] == "report-v1":
		adapter = investigator.SyntheticReport
	case len(os.Args) == 2 && os.Args[1] == "verification-v1":
		adapter = verification.WorkerOutput
	default:
		os.Exit(1)
	}
	if !limitResources() || !serve(os.Stdin, os.Stdout, adapter) {
		os.Exit(1)
	}
}

func limitResources() bool {
	for _, limit := range []struct {
		resource int
		ceiling  uint64
	}{
		{syscall.RLIMIT_CPU, 1},
		{syscall.RLIMIT_AS, 1 << 30},
		{syscall.RLIMIT_NOFILE, 16},
		{syscall.RLIMIT_CORE, 0},
		{syscall.RLIMIT_FSIZE, 0},
	} {
		var r syscall.Rlimit
		if syscall.Getrlimit(limit.resource, &r) != nil {
			return false
		}
		r.Max = min(r.Max, limit.ceiling)
		r.Cur = min(r.Cur, r.Max)
		if syscall.Setrlimit(limit.resource, &r) != nil {
			return false
		}
	}
	debug.SetMaxThreads(16)
	return true
}

// The adapter receives bytes, not a process handle, files, a tool registry or
// instructions to interpret. This interface is for trusted compiled code only.
type model func(string) string

func serve(in io.Reader, out io.Writer, adapter model) bool {
	data, err := io.ReadAll(io.LimitReader(in, investigator.MaxSnapshot+1))
	if err != nil || len(data) > investigator.MaxSnapshot {
		return false
	}
	text := adapter(string(data))
	if len(text) > investigator.MaxOutput {
		return false
	}
	n, err := io.WriteString(out, text)
	return err == nil && n == len(text)
}

func syntheticEcho(input string) string {
	const prefix = "synthetic model: "
	return prefix + input[:min(len(input), investigator.MaxOutput-len(prefix))]
}
