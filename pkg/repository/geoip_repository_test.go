package repository

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
	"github.com/oschwald/maxminddb-golang/v2"
	"github.com/stretchr/testify/require"

	"github.com/bldsoft/geos/pkg/entity"
)

func writeTestISPDB(t *testing.T, path string) {
	t.Helper()

	tree, err := mmdbwriter.New(mmdbwriter.Options{DatabaseType: "GeoIP2-ISP", IncludeReservedNetworks: true})
	require.NoError(t, err)
	_, network, err := net.ParseCIDR("203.0.113.0/24")
	require.NoError(t, err)
	require.NoError(t, tree.Insert(network, mmdbtype.Map{
		"isp":                      mmdbtype.String("test isp"),
		"autonomous_system_number": mmdbtype.Uint32(64500),
	}))

	f, err := os.Create(path)
	require.NoError(t, err)
	defer f.Close()
	_, err = tree.WriteTo(f)
	require.NoError(t, err)
}

func TestOpenPatchedDBMissingPatchKeepsOptionalDBEnabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "isp.mmdb")
		writeTestISPDB(t, dbPath)

		db := openPatchedDB[entity.ISP](DBConfig{
			LocalPath:       dbPath,
			PatchesLocation: filepath.Join(dir, "mistyped_patch.tar.gz"),
		}, string(MaxmindDBTypeISP), dir, false, nil)
		synctest.Wait()

		require.NotNil(t, db)
		require.Eventually(t, func() bool {
			_, err := db.CSV(t.Context(), true)
			return err == nil
		}, 5*time.Second, 10*time.Millisecond)

		var isp entity.ISP
		require.NoError(t, db.Lookup(t.Context(), netip.MustParseAddr("203.0.113.7"), &isp))
		require.Equal(t, "test isp", isp.ISP)
		require.EqualValues(t, 64500, isp.AutonomousSystemNumber)
	})
}

func writeTestCountryDB(t *testing.T, path string) {
	t.Helper()

	tree, err := mmdbwriter.New(mmdbwriter.Options{DatabaseType: "GeoIP2-City", IncludeReservedNetworks: true})
	require.NoError(t, err)
	_, network, err := net.ParseCIDR("203.0.113.0/24")
	require.NoError(t, err)
	require.NoError(t, tree.Insert(network, mmdbtype.Map{
		"country": mmdbtype.Map{"iso_code": mmdbtype.String("US")},
	}))

	f, err := os.Create(path)
	require.NoError(t, err)
	defer f.Close()
	_, err = tree.WriteTo(f)
	require.NoError(t, err)
}

func TestMaxmindDBWithCachedCSVDumpUpdateReloadsLocalPatch(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "country.mmdb")
	writeTestCountryDB(t, dbPath)

	patchPath := filepath.Join(dir, "country_patch.json")
	writePatch := func(isoCode string, geoNameID uint32, modTime time.Time) {
		t.Helper()
		body := fmt.Sprintf(`{"203.0.113.0/24": {"country": {"isoCode": %q, "geoNameID": %d}}}`, isoCode, geoNameID)
		require.NoError(t, os.WriteFile(patchPath, []byte(body), 0o644))
		require.NoError(t, os.Chtimes(patchPath, modTime, modTime))
	}
	writePatch("DE", 2921044, time.Now().Add(-2*time.Hour))

	db := openPatchedDB[entity.City](DBConfig{
		LocalPath:       dbPath,
		PatchesLocation: patchPath,
	}, "country", dir, false, nil)
	require.NotNil(t, db)

	ctx := context.Background()
	require.Eventually(t, func() bool {
		_, err := db.CSV(ctx, true)

		return err == nil
	}, 5*time.Second, 10*time.Millisecond)

	csvCountryID := func() string {
		t.Helper()

		dump, err := db.CSV(ctx, false)
		require.NoError(t, err)
		rows, err := csv.NewReader(dump).ReadAll()
		require.NoError(t, err)
		require.Len(t, rows, 2)
		countryColumn := slices.Index(rows[0], "country_geoname_id")
		require.NotEqual(t, -1, countryColumn)
		require.Equal(t, "203.0.113.0/24", rows[1][0])
		return rows[1][countryColumn]
	}
	require.Equal(t, "2921044", csvCountryID(), "CSV country before patch update")

	addr := netip.MustParseAddr("203.0.113.7")
	var country entity.City
	require.NoError(t, db.Lookup(ctx, addr, &country))
	require.Equal(t, "DE", country.Country.IsoCode)

	writePatch("FR", 3017382, time.Now().Add(2*time.Hour))
	require.NoError(t, db.Update(ctx, false))

	country = entity.City{}
	require.NoError(t, db.Lookup(ctx, addr, &country))
	require.Equal(t, "FR", country.Country.IsoCode)
	require.Equal(t, "3017382", csvCountryID(), "CSV country after patch update")
}

func TestISPPatchRefreshesASNCatalog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		cityPath := filepath.Join(dir, "city.mmdb")
		ispPath := filepath.Join(dir, "isp.mmdb")
		patchPath := filepath.Join(dir, "isp_patch.json")
		writeTestCountryDB(t, cityPath)
		writeTestISPDB(t, ispPath)

		initialTime := time.Now().Add(-time.Hour)
		require.NoError(t, os.WriteFile(patchPath, []byte(`{
			"198.51.100.0/24": {"autonomous_system_number": 64555, "autonomous_system_organization": "Patch ISP"},
			"2001:db8::/32": {"autonomousSystemNumber": 64556, "autonomousSystemOrganization": "Patch IPv6 ISP"}
		}`), 0o644))
		require.NoError(t, os.Chtimes(patchPath, initialTime, initialTime))
		repo := NewGeoIPRepository(GeoIPRepositoryConfig{
			City:       DBConfig{LocalPath: cityPath},
			ISP:        DBConfig{LocalPath: ispPath, PatchesLocation: patchPath},
			CSVDirPath: dir,
		})
		synctest.Wait()

		ctx := t.Context()
		asns, err := repo.ASNs(ctx, entity.ASNFilter{})
		require.NoError(t, err)
		require.ElementsMatch(t, []*entity.ASN{
			{ASN: 64500}, {ASN: 64555, ASO: "Patch ISP"}, {ASN: 64556, ASO: "Patch IPv6 ISP"},
		}, asns)

		updateTime := initialTime.Add(time.Minute)
		require.NoError(t, os.WriteFile(patchPath, []byte(`{"203.0.113.0/24": {}}`), 0o644))
		require.NoError(t, os.Chtimes(patchPath, updateTime, updateTime))
		repo.ispUpdater.lockFileName = filepath.Join(dir, "geoip_isp.lock")
		require.NoError(t, repo.ispUpdater.update(ctx, updateOptions{}))
		asns, err = repo.ASNs(ctx, entity.ASNFilter{})
		require.NoError(t, err)
		require.Empty(t, asns)
	})
}

func TestHostingPatchLookupAndBinaryExport(t *testing.T) {
	dir := t.TempDir()
	city := filepath.Join(dir, "city.mmdb")
	writeTestCountryDB(t, city)

	hosting := filepath.Join(dir, "hosting.mmdb")
	tree, err := mmdbwriter.New(mmdbwriter.Options{
		DatabaseType: "GeoIP2-Hosting", IncludeReservedNetworks: true,
	})
	require.NoError(t, err)
	_, network, err := net.ParseCIDR("198.18.0.0/24")
	require.NoError(t, err)
	require.NoError(t, tree.Insert(network, (entity.Hosting{Datacenter: "base", Domain: "base.example"}).ToMMDBType()))
	baseFile, err := os.Create(hosting)
	require.NoError(t, err)
	_, err = tree.WriteTo(baseFile)
	require.NoError(t, err)
	require.NoError(t, baseFile.Close())

	patch := filepath.Join(dir, "patch.json")
	patchBytes := []byte(`{"198.18.0.128/26": {"datacenter": "narrow", "domain": "narrow.example"}}`)
	require.NoError(t, os.WriteFile(patch, patchBytes, 0o644))

	archive := filepath.Join(dir, "patch.tar.gz")
	file, err := os.Create(archive)
	require.NoError(t, err)
	zipped := gzip.NewWriter(file)
	tarball := tar.NewWriter(zipped)
	for _, entry := range []struct {
		name string
		data []byte
	}{
		{"20-patch.json", patchBytes},
		{"10-patch.json", []byte(`{
			"198.18.0.0/24": {"datacenter": "json", "domain": "json.example"},
			"2001:db8::/32": {"datacenter": "ipv6", "domain": "ipv6.example"}
		}`)},
	} {
		require.NoError(t, tarball.WriteHeader(&tar.Header{Name: entry.name, Mode: 0o644, Size: int64(len(entry.data))}))
		_, err := tarball.Write(entry.data)
		require.NoError(t, err)
	}
	require.NoError(t, tarball.Close())
	require.NoError(t, zipped.Close())
	require.NoError(t, file.Close())

	for _, test := range []struct {
		name    string
		source  string
		results map[string]string
	}{
		{"direct JSON", patch, map[string]string{"198.18.0.127": "base", "198.18.0.128": "narrow", "198.18.0.192": "base"}},
		{"JSON archive", archive, map[string]string{"198.18.0.127": "json", "198.18.0.128": "narrow", "198.18.0.192": "json", "2001:db8::1": "ipv6"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := NewGeoIPRepository(GeoIPRepositoryConfig{
				City:       DBConfig{LocalPath: city},
				Hosting:    DBConfig{LocalPath: hosting, PatchesLocation: test.source},
				CSVDirPath: t.TempDir(),
			})
			ctx := t.Context()
			dump, err := repo.Database(ctx, MaxmindDBTypeHosting, DumpFormatMMDB)
			require.NoError(t, err)
			raw, err := io.ReadAll(dump.Data)
			require.NoError(t, err)
			exported, err := maxminddb.OpenBytes(raw)
			require.NoError(t, err)
			require.NoError(t, exported.Verify())
			require.Equal(t, "GeoIP2-Hosting", exported.Metadata.DatabaseType)
			for textIP, name := range test.results {
				ip := netip.MustParseAddr(textIP)
				want := entity.Hosting{Datacenter: name, Domain: name + ".example"}
				var live, binary entity.Hosting
				require.NoError(t, repo.dbHosting.Lookup(ctx, ip, &live))
				require.Equal(t, want, live, textIP)
				require.NoError(t, exported.Lookup(ip).Decode(&binary))
				require.Equal(t, want, binary, textIP)
			}
			require.Eventually(t, func() bool {
				_, err := repo.dbCity.CSV(ctx, true)
				if err != nil {
					return false
				}
				_, err = repo.dbHosting.CSV(ctx, true)
				return err == nil
			}, time.Second, time.Millisecond)
		})
	}
}

func TestColdCSVBuildWaitsForStartupLoads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		cityPath := filepath.Join(dir, "city.mmdb")
		ispPath := filepath.Join(dir, "isp.mmdb")
		writeTestCountryDB(t, cityPath)
		writeTestISPDB(t, ispPath)

		geoNamesAttemptDone := make(chan struct{})
		repo := NewGeoIPRepository(GeoIPRepositoryConfig{
			City:                           DBConfig{LocalPath: cityPath},
			ISP:                            DBConfig{LocalPath: ispPath},
			CSVDirPath:                     dir,
			InitialGeoNamesLoadAttemptDone: geoNamesAttemptDone,
		})
		defer func() {
			if geoNamesAttemptDone != nil {
				close(geoNamesAttemptDone)
			}
		}()
		ctx := t.Context()
		repo.cityUpdater.lockFileName = filepath.Join(dir, "geoip_city.lock")
		require.NoError(t, repo.StartUpdate(ctx, MaxmindDBTypeCity))
		synctest.Wait()

		asns, err := repo.ASNs(ctx, entity.ASNFilter{})
		require.NoError(t, err)
		require.Equal(t, []*entity.ASN{{ASN: 64500}}, asns)
		_, err = repo.dbCity.CSV(ctx, true)
		require.ErrorIs(t, err, ErrGeoIPCSVNotReady)
		_, err = repo.dbISP.CSV(ctx, true)
		require.ErrorIs(t, err, ErrGeoIPCSVNotReady)
		require.True(t, repo.cityUpdater.IsInProgress())

		close(geoNamesAttemptDone)
		geoNamesAttemptDone = nil
		synctest.Wait()

		_, err = repo.dbCity.CSV(ctx, true)
		require.NoError(t, err)
		_, err = repo.dbISP.CSV(ctx, true)
		require.NoError(t, err)
		require.False(t, repo.cityUpdater.IsInProgress())
	})
}
