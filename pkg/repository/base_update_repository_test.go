package repository

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/bldsoft/geos/pkg/utils"
	"github.com/stretchr/testify/require"
)

func TestStartupRecoveryDoesNotInterruptManualUpdate(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "update.lock")
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		finish := make(chan struct{})
		recovered := make(chan struct{}, 1)
		updater := NewBaseUpdateRepository(lockPath, 0, func(_ context.Context, force bool) error {
			if force {
				recovered <- struct{}{}
				return nil
			}

			close(started)
			<-finish
			return nil
		})
		require.NoError(t, updater.StartUpdate(t.Context()))
		<-started

		runDone := make(chan error, 1)
		go func() { runDone <- updater.Run(t.Context()) }()
		synctest.Wait()
		close(finish)

		require.NoError(t, <-runDone)
		require.Empty(t, recovered, "a live manual update must not trigger recovery")
		require.NoFileExists(t, lockPath)
	})
}

func TestStartupRecoveryKeepsLockAcrossRetries(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "update.lock")
	require.NoError(t, os.WriteFile(lockPath, nil, 0o600))

	synctest.Test(t, func(t *testing.T) {
		firstAttempt := make(chan struct{})
		attempts := 0
		updater := NewBaseUpdateRepository(lockPath, 0, func(_ context.Context, force bool) error {
			if !force {
				return nil
			}

			attempts++
			if attempts == 1 {
				close(firstAttempt)
				return errors.New("temporary download failure")
			}

			return nil
		})

		runDone := make(chan error, 1)
		go func() { runDone <- updater.Run(t.Context()) }()
		<-firstAttempt
		synctest.Wait()
		_, markerErr := os.Stat(lockPath)
		startErr := updater.StartUpdate(t.Context())

		require.NoError(t, <-runDone)
		require.NoError(t, markerErr)
		require.ErrorIs(t, startErr, utils.ErrUpdateInProgress)
		require.Equal(t, 2, attempts)
		require.NoFileExists(t, lockPath)
	})
}
