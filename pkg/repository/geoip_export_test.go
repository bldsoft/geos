package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bldsoft/geos/pkg/entity"
	"github.com/bldsoft/geos/pkg/storage/maxmind"
	"github.com/bldsoft/geos/pkg/storage/source"
	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
	"github.com/oschwald/maxminddb-golang/v2"
	"github.com/stretchr/testify/require"
)

const oldExportBuildEpoch = 1_700_000_100
const newExportBuildEpoch = 1_700_000_200

func TestMMDBExportMetadataMatchesPayloadDuringRefresh(t *testing.T) {
	repo, cached, patched := newExportTestRepository(t)
	gate := &exportMetadataGate{
		Database: patched.MultiMaxMindDB,
		observed: make(chan uint, 1),
		release:  make(chan struct{}),
	}
	gate.pending.Store(true)
	release := sync.OnceFunc(func() { close(gate.release) })
	defer release()
	patched.MultiMaxMindDB = maxmind.NewMultiMaxMindDB(gate)

	type result struct {
		database *entity.Database
		err      error
	}
	got := make(chan result, 1)
	go func() {
		db, err := repo.Database(t.Context(), MaxmindDBTypeISP, DumpFormatMMDB)
		got <- result{db, err}
	}()

	require.EqualValues(t, oldExportBuildEpoch, awaitExportTest(t, gate.observed))
	oldVersion := cached.CurrentVersion().DB
	update := make(chan error, 1)
	go func() { update <- cached.PatchedDatabase.Update(t.Context(), false) }()
	require.Eventually(t, func() bool {
		return cached.CurrentVersion().DB.Compare(oldVersion) > 0
	}, 5*time.Second, 10*time.Millisecond)
	release()

	export := awaitExportTest(t, got)
	require.NoError(t, awaitExportTest(t, update))
	require.NoError(t, export.err)
	require.EqualValues(t, newExportBuildEpoch, export.database.BuildEpoch)
	raw, err := io.ReadAll(export.database.Data)
	require.NoError(t, err)
	payload, err := maxminddb.OpenBytes(raw)
	require.NoError(t, err)
	require.EqualValues(t, newExportBuildEpoch, payload.Metadata.BuildEpoch)
}

func TestCSVExportRetainsSnapshotDuringRefresh(t *testing.T) {
	repo, cached, _ := newExportTestRepository(t)
	require.NoError(t, cached.updateDump(t.Context(), false))

	started := make(chan struct{}, 1)
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	cached.csvDumper = &exportCSVDumpGate{cached.csvDumper, started, resume}

	update := make(chan error, 1)
	go func() { update <- cached.Update(t.Context(), false) }()
	awaitExportTest(t, started)

	oldCSV, err := repo.Database(t.Context(), MaxmindDBTypeISP, DumpFormatCSV)
	require.NoError(t, err)
	require.EqualValues(t, oldExportBuildEpoch, oldCSV.BuildEpoch)
	raw, err := io.ReadAll(oldCSV.Data)
	require.NoError(t, err)
	require.Contains(t, string(raw), "old-isp")
	require.NotContains(t, string(raw), "new-isp")

	release()
	require.NoError(t, awaitExportTest(t, update))

	newCSV, err := repo.Database(t.Context(), MaxmindDBTypeISP, DumpFormatGzippedCSV)
	require.NoError(t, err)
	require.EqualValues(t, newExportBuildEpoch, newCSV.BuildEpoch)
	gz, err := gzip.NewReader(newCSV.Data)
	require.NoError(t, err)
	defer gz.Close()
	raw, err = io.ReadAll(gz)
	require.NoError(t, err)
	require.Contains(t, string(raw), "new-isp")
	require.NotContains(t, string(raw), "old-isp")
}

func TestCSVExportRetainsSnapshotAfterFailedRefreshAndRestart(t *testing.T) {
	repo, cached, patched := newExportTestRepository(t)
	require.NoError(t, cached.updateDump(t.Context(), false))

	dumpErr := errors.New("failed to generate CSV")
	cached.csvDumper = failingExportCSVDumper{cached.csvDumper, dumpErr}
	require.ErrorIs(t, cached.Update(t.Context(), false), dumpErr)

	current, err := repo.MetaData(t.Context(), MaxmindDBTypeISP)
	require.NoError(t, err)
	require.EqualValues(t, newExportBuildEpoch, current.BuildEpoch)

	checkOldCSV := func() {
		t.Helper()
		export, err := repo.Database(t.Context(), MaxmindDBTypeISP, DumpFormatCSV)
		require.NoError(t, err)
		require.EqualValues(t, oldExportBuildEpoch, export.BuildEpoch)
		data, err := io.ReadAll(export.Data)
		require.NoError(t, err)
		require.Contains(t, string(data), "old-isp")
	}
	checkOldCSV()

	reopened := &maxmindDBWithCachedCSVDump{
		PatchedDatabase: patched,
		csvDumpPath:     cached.csvDumpPath,
		fileRepository:  cached.fileRepository,
	}
	dump, err := reopened.loadCSVDump(t.Context())
	require.NoError(t, err)
	reopened.csvDump.Store(dump)
	repo.dbISP = reopened
	checkOldCSV()

	legacyMetadata, err := json.Marshal(dump.meta.PatchedMMDBVersion)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(reopened.dumpMetaDataPath(), legacyMetadata, 0o600))
	_, err = reopened.loadCSVDump(t.Context())
	require.Error(t, err)

	require.NoError(t, reopened.writeDumpMetadata(t.Context(), dump.meta))
	require.NoError(t, os.WriteFile(reopened.csvDumpPath, []byte("other payload"), 0o600))
	_, err = reopened.loadCSVDump(t.Context())
	require.Error(t, err)
}

func TestCurrentVersionDoesNotBlockWithoutDumpDuringUpdate(t *testing.T) {
	repo, cached, _ := newExportTestRepository(t)

	started := make(chan struct{}, 1)
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	cached.csvDumper = &exportCSVDumpGate{cached.csvDumper, started, resume}

	update := make(chan error, 1)
	go func() { update <- cached.Update(t.Context(), false) }()
	awaitExportTest(t, started)

	type result struct {
		version entity.PatchedMMDBVersion
		err     error
	}
	got := make(chan result, 1)
	go func() {
		v, err := repo.CurrentVersion(t.Context(), MaxmindDBTypeISP)
		got <- result{v, err}
	}()

	res := awaitExportTest(t, got)
	require.NoError(t, res.err)
	require.Equal(t, cached.CurrentVersion(), res.version)

	release()
	require.NoError(t, awaitExportTest(t, update))

	after, err := repo.CurrentVersion(t.Context(), MaxmindDBTypeISP)
	require.NoError(t, err)
	require.Equal(t, cached.csvDump.Load().meta.PatchedMMDBVersion, after)
}

func newExportTestRepository(t *testing.T) (*GeoIPRepository, *maxmindDBWithCachedCSVDump, *maxmind.PatchedDatabase) {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "isp.mmdb")
	require.NoError(t, os.WriteFile(path, exportMMDBFixture(t, oldExportBuildEpoch, "old-isp"), 0o600))
	updated := exportMMDBFixture(t, newExportBuildEpoch, "new-isp")
	previous := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: exportTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			return nil, fmt.Errorf("unexpected request method %s", req.Method)
		}
		status := http.StatusOK
		if req.Header.Get("Range") != "" {
			status = http.StatusPartialContent
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(updated)), Request: req}, nil
	})}
	t.Cleanup(func() { http.DefaultClient = previous })

	db, err := maxmind.Open(t.Context(), source.NewMMDBSource(path, "https://example.test/isp.mmdb"))
	require.NoError(t, err)
	patched := maxmind.NewPatchedDatabase(db)
	cached := &maxmindDBWithCachedCSVDump{
		PatchedDatabase: patched,
		csvDumper:       maxmind.NewCSVDumper[entity.ISP](patched),
		csvDumpPath:     filepath.Join(dir, "isp.csv.gz"),
		fileRepository:  source.NewLocalFileRepository(),
	}
	return &GeoIPRepository{dbISP: cached}, cached, patched
}

func exportMMDBFixture(t *testing.T, epoch int64, isp string) []byte {
	t.Helper()

	tree, err := mmdbwriter.New(mmdbwriter.Options{
		BuildEpoch:              epoch,
		DatabaseType:            "GeoIP2-ISP",
		IPVersion:               4,
		IncludeReservedNetworks: true,
	})
	require.NoError(t, err)
	_, network, err := net.ParseCIDR("203.0.113.0/24")
	require.NoError(t, err)
	require.NoError(t, tree.Insert(network, mmdbtype.Map{"isp": mmdbtype.String(isp)}))
	var buf bytes.Buffer
	_, err = tree.WriteTo(&buf)
	require.NoError(t, err)
	return buf.Bytes()
}

func awaitExportTest[T any](t *testing.T, next <-chan T) T {
	t.Helper()

	select {
	case value := <-next:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("export test step timed out")
		var zero T
		return zero
	}
}

type exportTestTransport func(*http.Request) (*http.Response, error)

func (f exportTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type exportMetadataGate struct {
	maxmind.Database
	pending  atomic.Bool
	observed chan uint
	release  chan struct{}
}

func (db *exportMetadataGate) MetaData(ctx context.Context) (*maxminddb.Metadata, error) {
	meta, err := db.Database.MetaData(ctx)
	if err == nil && db.pending.Swap(false) {
		db.observed <- meta.BuildEpoch
		<-db.release
	}
	return meta, err
}

type exportCSVDumpGate struct {
	maxmind.CSVDumper
	started chan<- struct{}
	resume  <-chan struct{}
}

func (db *exportCSVDumpGate) WriteCSVTo(ctx context.Context, w io.Writer) error {
	db.started <- struct{}{}
	<-db.resume
	return db.CSVDumper.WriteCSVTo(ctx, w)
}

type failingExportCSVDumper struct {
	maxmind.CSVDumper
	err error
}

func (db failingExportCSVDumper) WriteCSVTo(context.Context, io.Writer) error {
	return db.err
}
