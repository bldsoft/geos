package utils

import (
	"context"

	"golang.org/x/sync/semaphore"
)

var databaseUpdateSlot = semaphore.NewWeighted(1)

func RunDatabaseUpdate(ctx context.Context, update func() error) error {
	if err := databaseUpdateSlot.Acquire(ctx, 1); err != nil {
		return err
	}
	defer databaseUpdateSlot.Release(1)

	return update()
}
