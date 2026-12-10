package repository

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/bldsoft/geos/pkg/utils"
	"github.com/stretchr/testify/require"
)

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
