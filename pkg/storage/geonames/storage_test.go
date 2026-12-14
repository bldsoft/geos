package geonames

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bldsoft/geos/pkg/entity"
	"github.com/bldsoft/geos/pkg/storage/source"
	"github.com/bldsoft/geos/pkg/utils"
	"github.com/stretchr/testify/require"
)

func TestInitialLoadSeedsMissingBundledDumps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		bundled := source.NewGeoNamesSource(t.TempDir())
		bundledVersion := time.Unix(100, 0)
		writeGeoNamesTestDumps(t, bundled, geoNamesTestCityZip(t, "Bundled"), bundledVersion)

		dumps := source.NewGeoNamesSource(filepath.Join(t.TempDir(), "geoname"))
		require.NoError(t, os.Mkdir(filepath.Dir(dumps.CountriesFile.LocalPath), 0o755))
		const existingCountryFile = "# existing local country dump\n"
		require.NoError(t, os.WriteFile(dumps.CountriesFile.LocalPath, []byte(existingCountryFile), 0o644))
		localVersion := time.Unix(150, 0)
		require.NoError(t, os.Chtimes(dumps.CountriesFile.LocalPath, localVersion, localVersion))

		remote := &geoNamesTestRemote{}
		dumps.AdminDivisionsFile.RemoteFileRepository = remote
		dumps.Cities500File.RemoteFileRepository = remote
		storage := newStorage(ctx, dumps, filepath.Dir(bundled.Cities500File.LocalPath), true)

		cities, err := storage.Cities(ctx, entity.GeoNameFilter{})
		require.NoError(t, err)
		require.Len(t, cities, 1)
		require.Equal(t, "Bundled", cities[0].Name)
		require.Zero(t, remote.downloads)
		for _, file := range []*source.TSUpdatableFile{dumps.AdminDivisionsFile, dumps.Cities500File} {
			info, err := os.Stat(file.LocalPath)
			require.NoError(t, err)
			require.True(t, info.ModTime().Equal(bundledVersion))
		}
		countries, err := os.ReadFile(dumps.CountriesFile.LocalPath)
		require.NoError(t, err)
		require.Equal(t, existingCountryFile, string(countries))
		version, err := storage.CurrentVersion(ctx)
		require.NoError(t, err)
		require.True(t, version.Time().Equal(localVersion))
	})
}

func TestSlowInitialDownloadLeavesStartupGateAndDatabaseSlotFree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		dumps := source.NewGeoNamesSource(t.TempDir())
		writeGeoNamesTestDumps(t, dumps, nil, time.Unix(100, 0))
		require.NoError(t, os.Remove(dumps.Cities500File.LocalPath))

		remote := &slowGeoNamesDump{
			started: make(chan struct{}),
			data:    geoNamesTestCityZip(t, "Downloaded"),
		}
		dumps.Cities500File.RemoteFileRepository = remote
		storage := newStorage(ctx, dumps, t.TempDir(), false)
		synctest.Wait()

		select {
		case <-storage.InitialLoadAttemptDone():
		default:
			t.Fatal("startup gate is waiting for the download")
		}
		select {
		case <-remote.started:
		default:
			t.Fatal("download did not start")
		}
		_, err := storage.Cities(ctx, entity.GeoNameFilter{})
		require.ErrorIs(t, err, ErrGeoNameNotReady)
		acquireCtx, release := context.WithTimeout(ctx, time.Second)
		defer release()
		require.NoError(t, utils.RunDatabaseUpdate(acquireCtx, func() error { return nil }))
		require.ErrorIs(t, utils.RunDatabaseUpdate(acquireCtx, func() error {
			return storage.Update(acquireCtx, false)
		}), ErrGeoNameNotReady)

		time.Sleep(2 * loadAttemptTimeout)
		synctest.Wait()
		cities, err := storage.Cities(ctx, entity.GeoNameFilter{})
		require.NoError(t, err)
		require.Len(t, cities, 1)
		require.Equal(t, "Downloaded", cities[0].Name)
	})
}

func TestInstallMissingDumpKeepsExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cities500.zip")
	require.NoError(t, os.WriteFile(path, []byte("already downloaded"), 0o644))

	var storage GeoNameStorage
	require.NoError(t, storage.installMissingDump(t.Context(), path, strings.NewReader("bootstrap download"), time.Time{}))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "already downloaded", string(data))
}

type slowGeoNamesDump struct {
	source.ReadFileRepository
	started chan struct{}
	data    []byte
}

func (r *slowGeoNamesDump) Reader(ctx context.Context, _ string) (io.ReadCloser, error) {
	close(r.started)
	delay := time.NewTimer(2 * loadAttemptTimeout)
	defer delay.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-delay.C:
		return io.NopCloser(bytes.NewReader(r.data)), nil
	}
}

func TestFailedInitialLoadReleasesDatabaseSlotBeforeRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		dumps := source.NewGeoNamesSource(t.TempDir())
		writeGeoNamesTestDumps(t, dumps, []byte("invalid zip"), time.Unix(100, 0))

		storage := NewStorage(ctx, dumps)
		select {
		case <-storage.InitialLoadAttemptDone():
		case <-time.After(time.Second):
			t.Fatal("initial load did not finish")
		}
		_, err := storage.Cities(ctx, entity.GeoNameFilter{})
		require.ErrorIs(t, err, ErrGeoNameNotReady)

		acquireCtx, release := context.WithTimeout(ctx, time.Second)
		defer release()
		require.NoError(t, utils.RunDatabaseUpdate(acquireCtx, func() error { return nil }))

		require.NoError(t, os.WriteFile(dumps.Cities500File.LocalPath, geoNamesTestCityZip(t, "Recovered"), 0o644))
		time.Sleep(initialLoadRetryInterval)
		synctest.Wait()
		cities, err := storage.Cities(ctx, entity.GeoNameFilter{})
		require.NoError(t, err)
		require.Len(t, cities, 1)
		require.Equal(t, "Recovered", cities[0].Name)
	})
}

func TestRefreshRetriesDownloadedGeoNamesDumpAfterParseFailure(t *testing.T) {
	ctx := t.Context()
	dumps := source.NewGeoNamesSource(t.TempDir())
	initialVersion := time.Unix(100, 0)
	writeGeoNamesTestDumps(t, dumps, geoNamesTestCityZip(t, "Original"), initialVersion)

	dumps.CountriesFile.RemoteURL = ""
	dumps.AdminDivisionsFile.RemoteURL = ""
	remote := &geoNamesTestRemote{version: time.Unix(200, 0)}
	dumps.Cities500File.RemoteFileRepository = remote
	storage := NewStorage(ctx, dumps, true)

	refresh := func() error {
		return utils.RunDatabaseUpdate(ctx, func() error {
			return storage.Update(ctx, false)
		})
	}
	require.Error(t, refresh())
	require.Equal(t, 1, remote.downloads)
	version, err := storage.CurrentVersion(ctx)
	require.NoError(t, err)
	require.True(t, version.Time().Equal(initialVersion))
	update, err := storage.CheckUpdates(ctx)
	require.NoError(t, err)
	require.Equal(t, version, update.CurrentVersion)
	cities, err := storage.Cities(ctx, entity.GeoNameFilter{})
	require.NoError(t, err)
	require.Len(t, cities, 1)
	require.Equal(t, "Original", cities[0].Name)

	require.NoError(t, os.WriteFile(dumps.Cities500File.LocalPath, geoNamesTestCityZip(t, "Recovered"), 0o644))
	require.NoError(t, refresh())
	require.Equal(t, 1, remote.downloads)
	cities, err = storage.Cities(ctx, entity.GeoNameFilter{})
	require.NoError(t, err)
	require.Len(t, cities, 1)
	require.Equal(t, "Recovered", cities[0].Name)
	version, err = storage.CurrentVersion(ctx)
	require.NoError(t, err)
	diskVersion, err := dumps.CurrentVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, diskVersion, version)
}

func writeGeoNamesTestDumps(t *testing.T, dumps *source.GeoNamesSource, cities []byte, version time.Time) {
	t.Helper()
	for _, path := range []string{dumps.CountriesFile.LocalPath, dumps.AdminDivisionsFile.LocalPath} {
		require.NoError(t, os.WriteFile(path, nil, 0o644))
		require.NoError(t, os.Chtimes(path, version, version))
	}
	require.NoError(t, os.WriteFile(dumps.Cities500File.LocalPath, cities, 0o644))
	require.NoError(t, os.Chtimes(dumps.Cities500File.LocalPath, version, version))
}

func geoNamesTestCityZip(t *testing.T, name string) []byte {
	t.Helper()
	var contents bytes.Buffer
	archive := zip.NewWriter(&contents)
	file, err := archive.Create("cities500.txt")
	require.NoError(t, err)
	_, err = fmt.Fprintf(file, "1\t%s\t%s\t\t0\t0\tP\tPPL\tUS\t\t\t\t\t\t1000\t0\t0\tUTC\t2000-01-01\n", name, name)
	require.NoError(t, err)
	require.NoError(t, archive.Close())
	return contents.Bytes()
}

type geoNamesTestRemote struct {
	source.ReadFileRepository
	version   time.Time
	downloads int
}

func (r *geoNamesTestRemote) Reader(context.Context, string) (io.ReadCloser, error) {
	r.downloads++
	return io.NopCloser(strings.NewReader("invalid downloaded ZIP")), nil
}

func (r *geoNamesTestRemote) LastModified(context.Context, string) (time.Time, error) {
	return r.version, nil
}
