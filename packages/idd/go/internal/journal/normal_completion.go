package journal

import (
	"errors"
	"fmt"
	"os"
)

const NormalCompletionName = "initial-normal-completion"

func (j *LockedJob) NormalCompletion() (string, error) {
	present, err := j.dir.Exists(NormalCompletionName)
	if err != nil {
		return "", err
	}
	if !present {
		return "", os.ErrNotExist
	}
	raw, err := j.dir.Read(NormalCompletionName, maxInitialSize)
	if err != nil {
		return "", fmt.Errorf("unreadable normal completion record: %v", err)
	}
	return raw, nil
}

// NormalCompletionInitial verifies that initial execution has no pending handoff.
// The repository/job locks and the worker inventory are separate requirements.
func (j *LockedJob) NormalCompletionInitial() (InitialRecord, error) {
	r, err := j.ReadInitial()
	if err != nil {
		return InitialRecord{}, err
	}
	if r.Attempts == 0 || !(r.State == Blocked || r.State == Started && r.Exited) {
		return InitialRecord{}, errors.New("initial journal does not record a stopped attempt")
	}
	for _, name := range []string{"initial-start", "initial-completion-pending", "initial-abandoned"} {
		present, err := j.dir.Exists(name)
		if err != nil {
			return InitialRecord{}, err
		}
		if present {
			return InitialRecord{}, fmt.Errorf("unsettled or conflicting %s", name)
		}
	}
	return r, nil
}

func (j *LockedJob) RecordNormalCompletion(value string) error {
	if len(value) == 0 || len(value) > maxInitialSize {
		return ErrUnsupported
	}
	return j.dir.Create(NormalCompletionName, value)
}
