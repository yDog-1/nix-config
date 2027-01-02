package statedir

import (
	"errors"
	"io"
	"os"
	"syscall"
)

// Observation reads exact entries without creating or locking anything. The
// caller supplies a trusted state root. Entries below it never follow symlinks.
// Compare independent observations; this is not a transactional read lock.
type Observation struct {
	dir *os.File
}

func Observe(path string) (*Observation, error) {
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	return &Observation{dir}, nil
}

func (o *Observation) Close() error { return o.dir.Close() }

func (o *Observation) Child(name string) (*Observation, error) {
	f, err := openEntry(o.dir, name, os.O_RDONLY|syscall.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	return &Observation{f}, nil
}

// Stamp excludes access time, which can be updated by reads. It includes inode
// and change time so a replacement with identical contents is still a change.
type Stamp struct {
	Device, Inode     uint64
	Size              int64
	Mode              os.FileMode
	UID               uint32
	Modified, Changed syscall.Timespec
}

func stamp(f *os.File) (Stamp, error) {
	info, err := f.Stat()
	if err != nil {
		return Stamp{}, err
	}
	s := info.Sys().(*syscall.Stat_t)
	return Stamp{s.Dev, s.Ino, s.Size, info.Mode(), s.Uid, s.Mtim, s.Ctim}, nil
}

func (o *Observation) Stamp() (Stamp, error) { return stamp(o.dir) }

// Entry reads at most limit bytes of an exact regular file. A zero limit only
// observes the entry's metadata, not its contents.
func (o *Observation) Entry(name string, limit int64) (string, Stamp, error) {
	flags := os.O_RDONLY
	if limit == 0 {
		// Linux O_PATH inspects metadata without opening even a special file.
		flags = 0x200000
	}
	f, err := openEntry(o.dir, name, flags)
	if err != nil {
		return "", Stamp{}, err
	}
	defer f.Close()
	s, err := stamp(f)
	if err != nil || !s.Mode.IsRegular() || (limit > 0 && s.Size > limit) {
		return "", Stamp{}, errors.New("unreadable state entry")
	}
	if limit == 0 {
		return "", s, nil
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	after, statErr := stamp(f)
	if err != nil || statErr != nil || int64(len(b)) > limit || s != after {
		return "", Stamp{}, errors.New("unstable state entry")
	}
	return string(b), s, nil
}

func (o *Observation) Names(max int) ([]string, error) {
	names, err := o.dir.Readdirnames(max + 1)
	if len(names) > max || (err != nil && !errors.Is(err, io.EOF)) {
		return nil, errors.New("state directory inventory unavailable")
	}
	return names, nil
}
