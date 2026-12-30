package controller

import (
	"context"
	"errors"

	"idd/internal/github"
	"idd/internal/journal"
)

// InitialAbandonment reads a terminal reservation while the caller holds the issue lock.
func (e Engine) InitialAbandonment(ctx context.Context, number github.Number) (bool, error) {
	j, err := journal.OpenClaimedJob(e.initialJob(number))
	if err != nil {
		return false, err
	}
	defer j.Close()
	exists, err := j.AbandonmentExists()
	if err != nil || !exists {
		return false, err
	}
	target, _, err := e.abandonTarget(ctx, number)
	if err != nil || target == nil {
		return false, errors.Join(errors.New("abandonment target unavailable"), err)
	}
	_, err = j.ReadAbandonment(e.Repo, uint64(number), *target)
	return err == nil, err
}
