// Package statedir provides the Linux file and lock primitives shared with idd.
package statedir

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

var (
	ErrBusy = errors.New("state lock is busy")
	// ErrCommitUnconfirmed means the file might be visible but directory
	// metadata sync failed. Re-read under lock before taking another action.
	ErrCommitUnconfirmed = errors.New("state commit unconfirmed")
)

// Locked is an existing state directory claimed with the same Linux flock
// protocol as the reference. It is not safe for concurrent use or copying.
// Callers must follow the controller's lock ordering.
type Locked struct {
	root *os.Root
	dir  *os.File
	lock *os.File
}

func validName(name string) bool {
	return filepath.IsLocal(name) && filepath.Base(name) == name && name != "."
}

// Root.OpenFile can follow links within the root even with O_NOFOLLOW. State
// and locks must instead refer to the exact entries in the claimed directory.
func openEntry(dir *os.File, name string, flags int) (*os.File, error) {
	if !validName(name) {
		return nil, fmt.Errorf("invalid state basename %q", name)
	}
	fd, err := syscall.Openat(int(dir.Fd()), name, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0600)
	runtime.KeepAlive(dir)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

// TryLock attempts one nonblocking acquisition without truncating or replacing
// the lock inode. The caller is responsible for validating the directory.
func TryLock(dir, name string) (*Locked, error) {
	return lockEntry(dir, name, syscall.LOCK_EX|syscall.LOCK_NB)
}

// Lock waits for a short-lived state transaction, not for a running job.
func Lock(dir, name string) (*Locked, error) {
	return lockEntry(dir, name, syscall.LOCK_EX)
}

func lockEntry(dir, name string, flags int) (*Locked, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	parent, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	lock, err := openEntry(parent, name, os.O_CREATE|os.O_WRONLY)
	if err != nil {
		parent.Close()
		root.Close()
		return nil, err
	}
	info, err := lock.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("state lock is not a regular file")
	}
	if err == nil {
		err = syscall.Flock(int(lock.Fd()), flags)
		for errors.Is(err, syscall.EINTR) {
			err = syscall.Flock(int(lock.Fd()), flags)
		}
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = ErrBusy
		}
	}
	if err != nil {
		lock.Close()
		parent.Close()
		root.Close()
		return nil, err
	}
	return &Locked{root: root, dir: parent, lock: lock}, nil
}

func OpenClaimed(dir string) (*Locked, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	parent, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	return &Locked{root: root, dir: parent}, nil
}

// LockFile is borrowed for a poll subprocess to inherit the same flock.
// The caller must not close it or explicitly unlock it.
func (d *Locked) LockFile() *os.File { return d.lock }

func (d *Locked) Close() error {
	var unlock error
	if d.lock != nil {
		unlock = d.lock.Close()
	}
	return errors.Join(unlock, d.dir.Close(), d.root.Close())
}

func (d *Locked) Read(name string, size int64) (string, error) {
	file, err := openEntry(d.dir, name, os.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > size {
		return "", errors.New("state entry is not a bounded regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, size+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > size {
		return "", errors.New("state entry exceeds its size limit")
	}
	return string(data), nil
}

// Exists also detects dangling receipts. They must not allow an effect to be
// replayed just because reading a link target returned ENOENT.
func (d *Locked) Exists(name string) (bool, error) {
	if !validName(name) {
		return false, fmt.Errorf("invalid state basename %q", name)
	}
	_, err := d.root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (d *Locked) sync() error {
	if err := d.dir.Sync(); err != nil {
		return errors.Join(ErrCommitUnconfirmed, err)
	}
	return nil
}

// CreateReceipt never overwrites a prior receipt. On uncertain persistence it
// returns an error and leaves the new receipt alone; do not perform the effect.
func (d *Locked) CreateReceipt(name string) error {
	file, err := openEntry(d.dir, name, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return errors.Join(ErrCommitUnconfirmed, err)
	}
	return d.sync()
}

// Create installs a fully written file without replacing an existing entry.
func (d *Locked) Create(name, data string) error {
	if !validName(name) {
		return fmt.Errorf("invalid state basename %q", name)
	}
	tmpName := ".idd." + rand.Text()
	tmp, err := openEntry(d.dir, tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	defer d.root.Remove(tmpName)
	if _, err = io.WriteString(tmp, data); err != nil {
		tmp.Close()
		return err
	}
	if err = errors.Join(tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err = d.root.Link(tmpName, name); err != nil {
		return err
	}
	return d.sync()
}

func (d *Locked) Remove(name string) error {
	if !validName(name) {
		return fmt.Errorf("invalid state basename %q", name)
	}
	if err := d.root.Remove(name); err != nil {
		return err
	}
	return d.sync()
}

// Replace commits an already validated record using a same-directory atomic
// rename. The caller must read/validate any old record under this same lock.
func (d *Locked) Replace(name, data string) error {
	if !validName(name) {
		return fmt.Errorf("invalid state basename %q", name)
	}
	tmpName := ".idd." + rand.Text()
	tmp, err := openEntry(d.dir, tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			d.root.Remove(tmpName)
		}
	}()
	if _, err := io.WriteString(tmp, data); err != nil {
		tmp.Close()
		return err
	}
	if err := errors.Join(tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := d.root.Rename(tmpName, name); err != nil {
		return err
	}
	renamed = true
	return d.sync()
}
