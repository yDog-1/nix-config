package journal

import (
	"errors"
	"fmt"
	"os"

	"idd/internal/statedir"
)

const maxInitialSize = 64 * 1024

var ErrBusy = statedir.ErrBusy

// LockedJob is an existing job directory claimed with the same Linux flock
// protocol as issue-dev.sh. The caller must take the repository lock first
// whenever the operation also consults or changes repo-wide reservations.
type LockedJob struct{ dir *statedir.Locked }

func OpenLockedJob(dir string) (*LockedJob, error) {
	locked, err := statedir.TryLock(dir, "lock")
	if err != nil {
		return nil, err
	}
	return &LockedJob{dir: locked}, nil
}

// OpenClaimedJob opens a second view of a job whose lock is already held by the caller.
func OpenClaimedJob(dir string) (*LockedJob, error) {
	d, err := statedir.OpenClaimed(dir)
	if err != nil {
		return nil, err
	}
	return &LockedJob{dir: d}, nil
}

func (j *LockedJob) Close() error { return j.dir.Close() }

// ReplaceReceipt commits another entry under the same job lock.
func (j *LockedJob) ReplaceReceipt(name, value string) error { return j.dir.Replace(name, value) }

func (j *LockedJob) ReadReceipt(name string, limit int64) (string, error) {
	return j.dir.Read(name, limit)
}

func (j *LockedJob) ReadInitial() (InitialRecord, error) {
	raw, err := j.dir.Read(InitialName(), maxInitialSize)
	if err != nil {
		return InitialRecord{}, err
	}
	return DecodeInitial(raw)
}

// WriteInitial validates both records before modifying the journal. It cannot
// overwrite an unsupported format, including a dangling symlink, or turn
// an unrecognized old record into a fresh attempt. Unchanged bytes are not
// rewritten. The caller decides whether a validated transition is authorized.
func (j *LockedJob) WriteInitial(next string) error {
	if len(next) > maxInitialSize {
		return fmt.Errorf("%w: record too large", ErrUnsupported)
	}
	if _, err := DecodeInitial(next); err != nil {
		return err
	}
	old, err := j.ReadInitial()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && old.Raw == next {
		return nil
	}
	return j.dir.Replace(InitialName(), next)
}
