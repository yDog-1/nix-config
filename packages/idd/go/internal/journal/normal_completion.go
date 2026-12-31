package journal

import (
	"errors"
	"fmt"
	"os"
	"strings"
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

const initialStartName = "initial-start"

type NormalCompletionCandidate struct {
	InitialRecord
	HasStart bool
}

// NormalCompletionInitial is the strict consumer check: even a matching
// start receipt must have been settled before a record can release the slot.
func (j *LockedJob) NormalCompletionInitial() (InitialRecord, error) {
	r, err := j.normalCompletionCandidate(false)
	return r.InitialRecord, err
}

// UnrecordedNormalCompletion can inspect a matching start receipt, but only
// reconciliation may settle it, after independently proving workers are idle.
func (j *LockedJob) UnrecordedNormalCompletion() (NormalCompletionCandidate, error) {
	present, err := j.dir.Exists(NormalCompletionName)
	if err != nil {
		return NormalCompletionCandidate{}, err
	}
	if present {
		return NormalCompletionCandidate{}, errors.New("normal completion record already exists")
	}
	return j.normalCompletionCandidate(true)
}

func (j *LockedJob) normalCompletionCandidate(allowStart bool) (NormalCompletionCandidate, error) {
	r, err := j.ReadInitial()
	if err != nil {
		return NormalCompletionCandidate{}, err
	}
	if r.Attempts == 0 || !(r.State == Blocked || r.State == Started && r.Exited) {
		return NormalCompletionCandidate{}, errors.New("initial journal does not record a stopped attempt")
	}
	for _, name := range []string{"initial-completion-pending", "initial-abandoned"} {
		present, err := j.dir.Exists(name)
		if err != nil {
			return NormalCompletionCandidate{}, err
		}
		if present {
			return NormalCompletionCandidate{}, fmt.Errorf("unsettled or conflicting %s", name)
		}
	}
	present, err := j.dir.Exists(initialStartName)
	if err != nil {
		return NormalCompletionCandidate{}, err
	}
	if present {
		if !allowStart || r.Reason == WorkerInterrupted {
			return NormalCompletionCandidate{}, errors.New("unsettled initial-start without eligible settlement")
		}
		want := fmt.Sprintf("%s %d -\n", strings.TrimSuffix(InitialName(), ".event"), r.Attempts)
		got, err := j.ReadReceipt(initialStartName, int64(len(want)))
		if err != nil || got != want {
			return NormalCompletionCandidate{}, errors.New("initial-start does not match the stopped attempt")
		}
	}
	return NormalCompletionCandidate{r, present}, nil
}

// RecordNormalCompletion settles only the start the caller verified and
// reported stopped. A failed removal never proceeds to completion.
func (j *LockedJob) RecordNormalCompletion(value string, expected NormalCompletionCandidate) error {
	if len(value) == 0 || len(value) > maxInitialSize {
		return ErrUnsupported
	}
	current, err := j.UnrecordedNormalCompletion()
	if err != nil {
		return err
	}
	if current.Raw != expected.Raw || current.HasStart != expected.HasStart {
		return errors.New("initial journal or start receipt changed before normal completion")
	}
	if current.HasStart {
		if err := j.dir.Remove(initialStartName); err != nil {
			return err
		}
		settled, err := j.NormalCompletionInitial()
		if err != nil {
			return err
		}
		if settled.Raw != expected.Raw {
			return errors.New("initial journal changed during settlement")
		}
	}
	return j.dir.Create(NormalCompletionName, value)
}
