package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"syscall"
)

const (
	maxLegacyEvidence = 8 << 20
	linuxOPath        = 0x200000
)

type evidence struct {
	present bool
	stat    syscall.Stat_t
	text    string
}

var errEvidenceChanged = errors.New("evidence changed during inspection")

func openEvidenceAt(dir *os.File, name string, flags int) (*os.File, error) {
	fd, err := syscall.Openat(int(dir.Fd()), name, flags|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	runtime.KeepAlive(dir)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func openEvidencePath(root *os.File, path string, flags int) (*os.File, error) {
	parts := strings.Split(path, "/")
	dir := root
	for _, part := range parts[:len(parts)-1] {
		next, err := openEvidenceAt(dir, part, syscall.O_RDONLY|syscall.O_DIRECTORY)
		if dir != root {
			dir.Close()
		}
		if err != nil {
			return nil, err
		}
		dir = next
	}
	if dir != root {
		defer dir.Close()
	}
	return openEvidenceAt(dir, parts[len(parts)-1], flags)
}

// O_PATH observes metadata without opening a switch or a device for reading.
func readEvidence(root *os.File, path string, read bool) (evidence, error) {
	entry, err := openEvidencePath(root, path, linuxOPath)
	if errors.Is(err, syscall.ENOENT) {
		return evidence{}, nil
	}
	if err != nil {
		return evidence{}, err
	}
	defer entry.Close()
	before, err := evidenceStat(entry)
	if err != nil {
		return evidence{}, err
	}
	e := evidence{present: true, stat: before}
	if !read {
		return e, nil
	}
	if before.Mode&syscall.S_IFMT != syscall.S_IFREG || before.Size > maxLegacyEvidence {
		return evidence{}, errors.New("expected a bounded regular file")
	}
	// Read the pinned regular file, not whatever now occupies its pathname.
	file, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", entry.Fd()), os.O_RDONLY|syscall.O_NOATIME, 0)
	if err != nil {
		return evidence{}, err
	}
	defer file.Close()
	if opened, err := evidenceStat(file); err != nil || opened != before {
		return evidence{}, errEvidenceChanged
	}
	data, err := io.ReadAll(io.LimitReader(file, maxLegacyEvidence+1))
	if err != nil {
		return evidence{}, err
	}
	if after, err := evidenceStat(file); err != nil || after != before || int64(len(data)) != before.Size {
		return evidence{}, errEvidenceChanged
	}
	e.text = string(data)
	return e, nil
}

func evidenceStat(file *os.File) (syscall.Stat_t, error) {
	var stat syscall.Stat_t
	err := syscall.Fstat(int(file.Fd()), &stat)
	runtime.KeepAlive(file)
	stat.Atim = syscall.Timespec{} // Reads can change atime on some mounts.
	return stat, err
}

func captureLegacyCopy(path string, entries map[string]bool) (map[string]evidence, error) {
	fsRoot, err := os.Open("/")
	if err != nil {
		return nil, err
	}
	defer fsRoot.Close()
	root, err := openEvidencePath(fsRoot, strings.TrimPrefix(path, "/"), syscall.O_RDONLY|syscall.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	rootStat, err := evidenceStat(root)
	if err != nil {
		return nil, err
	}
	marker, err := readEvidence(root, "generation", false)
	if err != nil {
		return nil, fmt.Errorf("generation: %w", err)
	}
	values := map[string]evidence{".": {present: true, stat: rootStat}, "generation": marker}
	if marker.present {
		if marker.stat.Mode&syscall.S_IFMT == syscall.S_IFDIR {
			current, err := readEvidence(root, "generation/current", true)
			if err != nil {
				return nil, fmt.Errorf("generation/current: %w", err)
			}
			values["generation/current"] = current
		}
		return values, nil
	}
	for name, read := range entries {
		value, err := readEvidence(root, name, read)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		values[name] = value
	}
	return values, nil
}
