package repository

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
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

func TestDatabaseRefreshesRunOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		firstStarted := false
		firstCanFinish := make(chan struct{})
		finishFirst := sync.OnceFunc(func() { close(firstCanFinish) })
		defer finishFirst()

		first := NewBaseUpdateRepository(filepath.Join(dir, "city.lock"), 0, func(context.Context, bool) error {
			firstStarted = true
			<-firstCanFinish
			return nil
		})
		secondRuns := 0
		second := NewBaseUpdateRepository(filepath.Join(dir, "geonames.lock"), 0, func(context.Context, bool) error {
			secondRuns++
			return nil
		})

		require.NoError(t, first.StartUpdate(t.Context()))
		synctest.Wait()
		require.True(t, firstStarted)

		require.NoError(t, second.StartUpdate(t.Context()))
		synctest.Wait()
		require.True(t, second.IsInProgress())
		require.Zero(t, secondRuns)
		require.ErrorIs(t, second.StartUpdate(t.Context()), utils.ErrUpdateInProgress)

		finishFirst()
		synctest.Wait()
		require.Equal(t, 1, secondRuns)
		require.False(t, first.IsInProgress())
		require.False(t, second.IsInProgress())
	})
}

func TestCanceledQueuedRefreshReleasesLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		firstCanFinish := make(chan struct{})
		defer close(firstCanFinish)
		first := NewBaseUpdateRepository(filepath.Join(dir, "city.lock"), 0, func(context.Context, bool) error {
			<-firstCanFinish
			return nil
		})
		secondLock := filepath.Join(dir, "isp.lock")
		secondRan := false
		second := NewBaseUpdateRepository(secondLock, 0, func(context.Context, bool) error {
			secondRan = true
			return nil
		})

		require.NoError(t, first.StartUpdate(t.Context()))
		synctest.Wait()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- second.update(ctx, updateOptions{}) }()
		synctest.Wait()
		require.True(t, second.IsInProgress())
		require.False(t, secondRan)

		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
		require.False(t, second.IsInProgress())
		require.False(t, secondRan)
		require.NoFileExists(t, secondLock)
	})
}
