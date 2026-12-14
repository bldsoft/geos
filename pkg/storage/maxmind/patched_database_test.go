package maxmind

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bldsoft/geos/pkg/entity"
	"github.com/bldsoft/geos/pkg/storage/source"
	"github.com/bldsoft/geos/pkg/utils"
	"github.com/oschwald/maxminddb-golang/v2"
	"github.com/stretchr/testify/require"
)

func TestPatchOverridesBaseCity(t *testing.T) {
	baseJSON := `{
		"38.65.120.0/22": {
			"country": {"isoCode": "US", "names": {"en": "United States"}},
			"city": {"names": {"en": "Marble Hill"}}
		},
		"8.8.8.0/24": {
			"country": {"isoCode": "US", "names": {"en": "United States"}},
			"city": {"names": {"en": "Mountain View"}}
		}
	}`
	patchJSON := `{
		"38.65.120.0/22": {
			"country": {"isoCode": "VE", "names": {"en": "Venezuela"}},
			"city": {"names": {"en": "La Villa del Rosario"}}
		}
	}`

	basePatch := mustDatabasePatch(t, baseJSON)
	base := &MaxmindDatabase{}
	raw := append([]byte(nil), basePatch.dbRaw...)
	base.reader.Store(basePatch.db)
	base.dbRaw.Store(&raw)

	dir := t.TempDir()
	patchPath := filepath.Join(dir, "city_patch.json")
	require.NoError(t, os.WriteFile(patchPath, []byte(patchJSON), 0o644))
	custom := NewCustomDatabase(context.Background(), source.NewTSUpdatableFile(patchPath, "https://example.com/city_patch.json"))

	db := NewPatchedDatabase(base).SetCustom(custom)

	var patched entity.Country
	err := db.Lookup(context.Background(), netip.MustParseAddr("38.65.120.8"), &patched)
	require.NoError(t, err)
	require.Equal(t, "VE", patched.Country.IsoCode)
	require.Equal(t, "Venezuela", patched.Country.Names["en"])

	var untouched entity.Country
	err = db.Lookup(context.Background(), netip.MustParseAddr("8.8.8.8"), &untouched)
	require.NoError(t, err)
	require.Equal(t, "US", untouched.Country.IsoCode)
	require.Equal(t, "United States", untouched.Country.Names["en"])

	var missing entity.Country
	err = db.Lookup(context.Background(), netip.MustParseAddr("1.1.1.1"), &missing)
	require.ErrorIs(t, err, utils.ErrNotFound)
}

func TestEmptyCustomPatchMetadata(t *testing.T) {
	basePatch := mustDatabasePatch(t, `{
		"8.8.8.0/24": {
			"country": {"isoCode": "US", "names": {"en": "United States"}}
		}
	}`)
	base := &MaxmindDatabase{}
	raw := append([]byte(nil), basePatch.dbRaw...)
	base.reader.Store(basePatch.db)
	base.dbRaw.Store(&raw)

	patchPath := filepath.Join(t.TempDir(), "missing_patch.json")
	custom := NewCustomDatabase(context.Background(), source.NewTSUpdatableFile(patchPath, ""))

	_, err := custom.MetaData(context.Background())
	require.ErrorIs(t, err, ErrNoDatabases)
	require.ErrorContains(t, err, patchPath)

	baseMeta, err := base.MetaData(context.Background())
	require.NoError(t, err)

	got, err := NewPatchedDatabase(base).SetCustom(custom).MetaData(context.Background())
	require.NoError(t, err)
	require.Equal(t, baseMeta.DatabaseType, got.DatabaseType)
	require.Equal(t, baseMeta.BuildEpoch, got.BuildEpoch)
	require.Equal(t, baseMeta.NodeCount, got.NodeCount)
}

func TestLocalPatchReloadsOnMtime(t *testing.T) {
	t.Parallel()

	v1 := `{
		"38.65.120.0/22": {
			"country": {"isoCode": "US", "names": {"en": "United States"}}
		}
	}`
	v2 := `{
		"38.65.120.0/22": {
			"country": {"isoCode": "VE", "names": {"en": "Venezuela"}}
		}
	}`

	dir := t.TempDir()
	patchPath := filepath.Join(dir, "city_patch.json")
	require.NoError(t, os.WriteFile(patchPath, []byte(v1), 0o644))
	past := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(patchPath, past, past))

	ctx := context.Background()
	custom := NewCustomDatabase(ctx, source.NewTSUpdatableFile(patchPath, ""))

	var got entity.Country
	err := custom.Lookup(ctx, netip.MustParseAddr("38.65.120.8"), &got)
	require.NoError(t, err)
	require.Equal(t, "US", got.Country.IsoCode)

	require.NoError(t, os.WriteFile(patchPath, []byte(v2), 0o644))
	future := time.Now().Add(2 * time.Hour)
	require.NoError(t, os.Chtimes(patchPath, future, future))

	upd, err := custom.CheckUpdates(ctx)
	require.NoError(t, err)
	require.Greater(t, upd.RemoteVersion.Compare(upd.CurrentVersion), 0)

	require.NoError(t, custom.Update(ctx, false))

	got = entity.Country{}
	err = custom.Lookup(ctx, netip.MustParseAddr("38.65.120.8"), &got)
	require.NoError(t, err)
	require.Equal(t, "VE", got.Country.IsoCode)
}

func TestMergedRawDataCachedUntilUpdate(t *testing.T) {
	t.Parallel()

	basePatch := mustDatabasePatch(t, `{
		"8.8.8.0/24": {
			"country": {"isoCode": "US", "names": {"en": "United States"}}
		}
	}`)
	ctx := context.Background()
	dir := t.TempDir()
	basePath := filepath.Join(dir, "base.mmdb")
	require.NoError(t, os.WriteFile(basePath, basePatch.dbRaw, 0o644))
	base, err := Open(ctx, source.NewMMDBSource(basePath, ""))
	require.NoError(t, err)
	patchPath := filepath.Join(dir, "city_patch.json")
	require.NoError(t, os.WriteFile(patchPath, []byte(`{
		"38.65.120.0/22": {
			"country": {"isoCode": "VE", "names": {"en": "Venezuela"}}
		}
	}`), 0o644))
	initialMtime := time.Unix(1_750_000_000, 0)
	require.NoError(t, os.Chtimes(patchPath, initialMtime, initialMtime))

	custom := NewCustomDatabase(ctx, source.NewTSUpdatableFile(patchPath, ""))
	db := NewPatchedDatabase(base).SetCustom(custom)

	before := db.mergeCount.Load()
	first, err := db.RawData(ctx)
	require.NoError(t, err)
	second, err := db.RawData(ctx)
	require.NoError(t, err)
	require.Equal(t, before+1, db.mergeCount.Load())

	firstBytes, err := io.ReadAll(first)
	require.NoError(t, err)
	secondBytes, err := io.ReadAll(second)
	require.NoError(t, err)
	require.Equal(t, firstBytes, secondBytes)

	require.NoError(t, os.WriteFile(patchPath, []byte(`{
		"38.65.120.0/22": {
			"country": {"isoCode": "US", "names": {"en": "United States"}}
		}
	}`), 0o644))
	// Both patches share an MMDB build epoch because it has second precision.
	updatedMtime := initialMtime.Add(500 * time.Millisecond)
	require.NoError(t, os.Chtimes(patchPath, updatedMtime, updatedMtime))
	require.NoError(t, db.Update(ctx, false))

	third, err := db.RawData(ctx)
	require.NoError(t, err)
	thirdBytes, err := io.ReadAll(third)
	require.NoError(t, err)
	merged, err := maxminddb.OpenBytes(thirdBytes)
	require.NoError(t, err)

	addr := netip.MustParseAddr("38.65.120.8")
	var lookup, exported entity.Country
	require.NoError(t, db.Lookup(ctx, addr, &lookup))
	require.Equal(t, "US", lookup.Country.IsoCode, "lookup after patch update")
	require.NoError(t, merged.Lookup(addr).Decode(&exported))
	require.Equal(t, "US", exported.Country.IsoCode, "exported MMDB country after patch update")
	require.Equal(t, before+2, db.mergeCount.Load(), "merged cache was rebuilt")
	require.NotEqual(t, firstBytes, thirdBytes)
}

func TestRawDataNotBlockedDuringUpdate(t *testing.T) {
	t.Parallel()

	basePatch := mustDatabasePatch(t, `{
		"8.8.8.0/24": {
			"country": {"isoCode": "US", "names": {"en": "United States"}}
		}
	}`)
	ctx := context.Background()
	dir := t.TempDir()
	basePath := filepath.Join(dir, "base.mmdb")
	require.NoError(t, os.WriteFile(basePath, basePatch.dbRaw, 0o644))
	base, err := Open(ctx, source.NewMMDBSource(basePath, ""))
	require.NoError(t, err)

	patchPath := filepath.Join(dir, "city_patch.json")
	require.NoError(t, os.WriteFile(patchPath, []byte(`{
		"38.65.120.0/22": {
			"country": {"isoCode": "VE", "names": {"en": "Venezuela"}}
		}
	}`), 0o644))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	entered := make(chan struct{})
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-entered:
			default:
				close(entered)
			}
			<-r.Context().Done()
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	custom := NewCustomDatabase(ctx, source.NewTSUpdatableFile(patchPath, "http://"+ln.Addr().String()+"/patch.json"))
	db := NewPatchedDatabase(base).SetCustom(custom)

	updateCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	updateErr := make(chan error, 1)
	go func() {
		updateErr <- db.Update(updateCtx, false)
	}()

	select {
	case <-entered:
	case err := <-updateErr:
		t.Fatalf("update returned before blocking: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("update did not reach the remote")
	}

	rawErr := make(chan error, 1)
	go func() {
		reader, err := db.RawData(context.Background())
		if err != nil {
			rawErr <- err
			return
		}
		_, err = io.ReadAll(reader)
		rawErr <- err
	}()

	select {
	case err := <-rawErr:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("RawData blocked while Update was in progress")
	}

	select {
	case err := <-updateErr:
		t.Fatalf("update returned while RawData ran: %v", err)
	default:
	}

	cancel()
	select {
	case err := <-updateErr:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("update did not return after cancel")
	}
}

func TestMergedRawDataSharesCachedBytes(t *testing.T) {
	t.Parallel()

	basePatch := mustDatabasePatch(t, `{"8.8.8.0/24": {"country": {"isoCode": "US"}}}`)
	patch := mustDatabasePatch(t, `{"38.65.120.0/22": {"country": {"isoCode": "VE"}}}`)
	db := NewMultiMaxMindDB(basePatch, patch)
	ctx := context.Background()

	first, err := db.RawData(ctx)
	require.NoError(t, err)
	second, err := db.RawData(ctx)
	require.NoError(t, err)

	firstBytes := first.(*bytes.Buffer).Bytes()
	secondBytes := second.(*bytes.Buffer).Bytes()
	require.NotEmpty(t, firstBytes)
	require.Same(t, &firstBytes[0], &secondBytes[0])
	require.Equal(t, uint32(1), db.mergeCount.Load())
}

func TestMergedBuildEpoch(t *testing.T) {
	t.Parallel()

	db := NewMultiMaxMindDB()
	require.Equal(t, uint(10), db.mergedBuildEpoch(10))
	require.Equal(t, uint(20), db.mergedBuildEpoch(10, 20))
	require.Equal(t, uint(11), db.mergedBuildEpoch(10, 5))
	require.Equal(t, uint(20), db.mergedBuildEpoch(10, 5, 20))
	require.Equal(t, uint(10), db.mergedBuildEpoch(10, 10))
}

func TestMergedDatabaseUsesBaseMetadata(t *testing.T) {
	t.Parallel()

	const (
		baseEpoch  = uint(1_700_000_000)
		olderPatch = int64(1_600_000_000)
		newerPatch = int64(1_800_000_000)
	)

	ctx := context.Background()
	db := patchedDBWithEpoch(t, time.Unix(olderPatch, 0), baseEpoch)

	meta, err := db.MetaData(ctx)
	require.NoError(t, err)
	require.Equal(t, "GeoIP2-City", meta.DatabaseType)
	require.Equal(t, []string{"en"}, meta.Languages)
	require.Equal(t, uint(6), meta.IPVersion)
	require.Equal(t, uint(28), meta.RecordSize)
	require.Equal(t, "GeoIP2 City database patched by GEOS service.", meta.Description["en"])
	require.Equal(t, baseEpoch+1, meta.BuildEpoch)

	fileMeta := metadataOf(t, db)
	require.Equal(t, meta.DatabaseType, fileMeta.DatabaseType)
	require.Equal(t, meta.Languages, fileMeta.Languages)
	require.Equal(t, meta.IPVersion, fileMeta.IPVersion)
	require.Equal(t, meta.RecordSize, fileMeta.RecordSize)
	require.Equal(t, meta.Description["en"], fileMeta.Description["en"])
	require.Equal(t, meta.BuildEpoch, fileMeta.BuildEpoch)

	newer := patchedDBWithEpoch(t, time.Unix(newerPatch, 0), baseEpoch)
	customMeta, err := newer.custom.MetaData(ctx)
	require.NoError(t, err)
	require.Equal(t, uint(newerPatch), customMeta.BuildEpoch)

	newerMeta, err := newer.MetaData(ctx)
	require.NoError(t, err)
	require.Equal(t, uint(newerPatch), newerMeta.BuildEpoch)
	require.Equal(t, uint(newerPatch), metadataOf(t, newer).BuildEpoch)
}

func patchedDBWithEpoch(t *testing.T, patchTime time.Time, baseEpoch uint) *PatchedDatabase {
	t.Helper()

	basePatch := mustDatabasePatch(t, `{
		"8.8.8.0/24": {
			"country": {"isoCode": "US", "names": {"en": "United States"}}
		}
	}`)
	basePatch.WithMetadata(maxminddb.Metadata{
		DatabaseType:             "GeoIP2-City",
		Description:              map[string]string{"en": "GeoIP2 City database"},
		Languages:                []string{"en"},
		BinaryFormatMajorVersion: 2,
		IPVersion:                6,
		RecordSize:               28,
		BuildEpoch:               baseEpoch,
		NodeCount:                basePatch.db.Metadata.NodeCount,
	})
	base := &MaxmindDatabase{}
	raw := append([]byte(nil), basePatch.dbRaw...)
	base.reader.Store(basePatch.db)
	base.dbRaw.Store(&raw)

	dir := t.TempDir()
	patchPath := filepath.Join(dir, "city_patch.json")
	require.NoError(t, os.WriteFile(patchPath, []byte(`{
		"38.65.120.0/22": {
			"country": {"isoCode": "VE", "names": {"en": "Venezuela"}}
		}
	}`), 0o644))
	require.NoError(t, os.Chtimes(patchPath, patchTime, patchTime))

	custom := NewCustomDatabase(context.Background(), source.NewTSUpdatableFile(patchPath, ""))
	return NewPatchedDatabase(base).SetCustom(custom)
}

func metadataOf(t *testing.T, db *PatchedDatabase) maxminddb.Metadata {
	t.Helper()

	raw, err := db.RawData(context.Background())
	require.NoError(t, err)
	data, err := io.ReadAll(raw)
	require.NoError(t, err)
	reader, err := maxminddb.OpenBytes(data)
	require.NoError(t, err)
	return reader.Metadata
}

func mustDatabasePatch(t *testing.T, body string) *DatabasePatch {
	t.Helper()
	reader, err := NewJSONRecordReader(strings.NewReader(body))
	require.NoError(t, err)
	patch, err := NewDatabasePatch(reader)
	require.NoError(t, err)
	return patch
}
