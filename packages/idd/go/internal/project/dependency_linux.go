package project

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

// Inspect the same case-insensitive managed namespaces as the controller's
// dependency report. A marker of any type (even a dangling link) is evidence
// against readiness. An unsafe path or incomplete read is not absence.
func (l *Local) abandonment(r Ref) (bool, error) {
	repo := l.Repos[strings.ToLower(r.Repository.NameWithOwner)]
	if repo == "" {
		return false, nil
	}
	owner, name, _ := strings.Cut(repo, "/")
	root, err := os.Open(l.State)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer root.Close()
	jobs, err := openDirectoryAt(root, "jobs")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer jobs.Close()
	return matchingDirectory(jobs, owner, func(ownerDir *os.File) (bool, error) {
		return matchingDirectory(ownerDir, name, func(repoDir *os.File) (bool, error) {
			issue, err := openDirectoryAt(repoDir, fmt.Sprintf("issue-%d", r.Number))
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			defer issue.Close()
			// O_PATH|O_NOFOLLOW observes the marker itself without opening
			// its contents, following a link, or blocking on special files.
			const oPath = 0x200000 // Linux O_PATH
			fd, err := syscall.Openat(int(issue.Fd()), "initial-abandoned", oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
			switch {
			case err == nil:
				syscall.Close(fd)
				return true, nil
			case errors.Is(err, os.ErrNotExist):
				return false, nil
			default:
				return false, err
			}
		})
	})
}

func openDirectoryAt(p *os.File, name string) (*os.File, error) {
	fd, err := syscall.Openat(int(p.Fd()), name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func matchingDirectory(p *os.File, wanted string, visit func(*os.File) (bool, error)) (bool, error) {
	entries, err := p.Readdirnames(4097)
	if err != nil && !errors.Is(err, io.EOF) || len(entries) > 4096 {
		return false, errors.New("job namespace incomplete")
	}
	for _, name := range entries {
		if strings.IndexFunc(name, func(r rune) bool { return r > 127 }) != -1 || !strings.EqualFold(name, wanted) {
			continue
		}
		dir, err := openDirectoryAt(p, name)
		if err != nil {
			return false, err
		}
		found, err := visit(dir)
		dir.Close()
		if found || err != nil {
			return found, err
		}
	}
	return false, nil
}

func (l *Local) dependencyEvidence(i Issue) Evidence {
	var unknown bool
	for _, dep := range i.CompletedDependencies {
		abandoned, err := l.abandonment(dep)
		if abandoned {
			return Evidence{Waiting, "prerequisite recorded as abandoned by idd"}
		}
		unknown = unknown || err != nil
	}
	if unknown {
		return Evidence{Unknown, "idd prerequisite abandonment state unavailable"}
	}
	return Evidence{}
}
