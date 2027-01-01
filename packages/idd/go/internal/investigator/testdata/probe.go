// Test-only payload; never installed or selectable as a model.
package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

func main() {
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		os.Exit(1)
	}
	mode, paths, _ := strings.Cut(string(input), "\n")
	switch mode {
	case "overflow":
		fmt.Print(strings.Repeat("x", 8192))
	case "block":
		fmt.Print("partial output must not escape on timeout")
		// Keep the worker alive without a filesystem or network endpoint.
		read, write, err := os.Pipe()
		if err != nil {
			os.Exit(1)
		}
		defer write.Close()
		defer read.Close()
		read.Read(make([]byte, 1))
	case "inspect":
		entries, err := os.ReadDir("/")
		if err != nil || len(entries) != 1 || entries[0].Name() != "worker" || os.Getenv("IDD_SYNTHETIC_CREDENTIAL") != "" {
			fmt.Print("unexpected root or environment")
			return
		}
		for _, path := range strings.Split(paths, "\n") {
			if _, err := os.Open(path); !os.IsNotExist(err) {
				fmt.Print("unexpected host input")
				return
			}
		}
		for _, path := range []string{"/new-file", "/worker"} {
			if _, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600); err == nil {
				fmt.Print("unexpected filesystem write")
				return
			}
		}
		const afVSock = 40 // linux/socket.h; not exported by syscall
		for _, family := range []int{syscall.AF_INET, syscall.AF_UNIX, afVSock} {
			if _, err := syscall.Socket(family, syscall.SOCK_STREAM, 0); err != syscall.EPERM {
				fmt.Print("socket creation not denied by filter")
				return
			}
		}
		if _, err := syscall.Setsid(); err != syscall.EPERM || syscall.Setpgid(0, 0) != syscall.EPERM {
			fmt.Print("process group escape not denied by filter")
			return
		}
		if syscall.Getppid() > 1 {
			fmt.Print("unexpected PID namespace")
			return
		}
		fmt.Print("isolated")
	default:
		os.Exit(1)
	}
}
