package maxmind

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bldsoft/geos/pkg/entity"
	"github.com/bldsoft/geos/pkg/storage/source"
	"github.com/bldsoft/geos/pkg/utils"
	"github.com/stretchr/testify/require"
)

func FuzzTypedPatchIngestion(f *testing.F) {
	f.Add(uint8(0), uint32(42), "City")
	f.Add(uint8(29), uint32(64555), "ISP")
	f.Add(uint8(10), uint32(127), "Hosting")
	f.Add(uint8(32), uint32(1), "invalid prefix")
	f.Add(uint8(64), uint32(1), "invalid City field")
	f.Add(uint8(65), uint32(1), "invalid ISP field")
	f.Add(uint8(66), uint32(1), "invalid Hosting field")

	f.Fuzz(func(t *testing.T, flags uint8, value uint32, label string) {
		label = strings.ToValidUTF8(label[:min(len(label), 48)], "\uFFFD")
		kind := (flags & 3) % 3
		decoder := []PatchDecoder{
			JSONPatchDecoder[entity.City]{},
			JSONPatchDecoder[entity.ISP]{},
			JSONPatchDecoder[entity.Hosting]{},
		}[kind]

		wideNetwork, wide := fuzzPatchNetwork(value, flags&4 != 0, flags&8 != 0)
		ip := wideNetwork.Addr()
		narrow := netip.PrefixFrom(ip, ip.BitLen()).String()
		wideIP := wideNetwork.Masked().Addr()
		outside := wideIP.Prev()
		failure := (flags >> 5) % 3
		if failure == 1 {
			narrow = fmt.Sprintf("%s/%d", ip, ip.BitLen()+1+int(value%256))
		}
		narrowRecord, wantNarrow := fuzzPatchFields(kind, flags&16 != 0, failure == 2, value, "narrow-"+label)
		wideRecord, wantWide := fuzzPatchFields(kind, flags&16 == 0, false, value^(1<<31), "wide-"+label)

		check := func(path string) *CustomDatabase {
			db := &CustomDatabase{
				source:  source.NewTSUpdatableFile(path, ""),
				decoder: decoder,
			}
			err := db.update(t.Context())
			if failure == 0 {
				require.NoError(t, err)
				return db
			}
			if failure == 1 {
				require.ErrorContains(t, err, narrow)
			} else {
				require.ErrorContains(t, err, "decode patch for "+narrow)
			}
			return nil
		}

		dir := t.TempDir()
		jsonPath := filepath.Join(dir, "patch.json")
		contents, err := json.Marshal(map[string]any{wide: wideRecord, narrow: narrowRecord})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(jsonPath, contents, 0o600))
		if db := check(jsonPath); db != nil {
			assertFuzzPatchLookups(t, db, ip, wideIP, outside, wantNarrow, wantWide)
		}

		archivePath := filepath.Join(dir, "patch.tar.gz")
		entries := [...]fuzzPatchEntry{
			{"10-narrow.JSON", narrow, narrowRecord},
			{"20-wide.json", wide, wideRecord},
		}
		// A later filename wins even when it covers a wider CIDR. Both packing
		// orders must produce that same winner.
		for i := range entries {
			writeFuzzPatchArchive(t, archivePath, entries[i], entries[1-i])
			if db := check(archivePath); db != nil {
				assertFuzzPatchLookups(t, db, ip, wideIP, outside, wantWide, wantWide)
			}
		}
	})
}

func fuzzPatchNetwork(value uint32, ipv6, nonCanonical bool) (netip.Prefix, string) {
	host := byte(value) | 1
	ip := netip.AddrFrom4([4]byte{198, 18, byte(value >> 8), host})
	if ipv6 {
		ip = netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, byte(value >> 16), byte(value >> 8), 15: host})
	}
	bits := ip.BitLen() - 8
	wide := netip.PrefixFrom(ip, bits)
	if !nonCanonical {
		return wide, wide.Masked().String()
	}
	if ipv6 {
		return wide, fmt.Sprintf("2001:0DB8:%04X:0000:0000:0000:0000:%04X/%d", uint16(value>>8), host, bits)
	}
	return wide, wide.String()
}

// Decode independently of the entity types used to encode the patch.
type fuzzPatchLookup struct {
	City struct {
		ID    uint64            `maxminddb:"geoname_id"`
		Names map[string]string `maxminddb:"names"`
	} `maxminddb:"city"`
	ISP        string `maxminddb:"isp"`
	ASN        uint32 `maxminddb:"autonomous_system_number"`
	Datacenter string `maxminddb:"datacenter"`
	Domain     string `maxminddb:"domain"`
}

func fuzzPatchFields(kind uint8, snakeCase, invalid bool, id uint32, name string) (map[string]any, fuzzPatchLookup) {
	var want fuzzPatchLookup
	var number any = id
	if invalid {
		number = name
	}
	switch kind {
	case 0:
		want.City.ID = uint64(id)
		want.City.Names = map[string]string{"en": name}
		return map[string]any{"city": map[string]any{"geoNameID": number, "names": want.City.Names}}, want
	case 1:
		want.ISP, want.ASN = name, id
		asnKey := "autonomousSystemNumber"
		if snakeCase {
			asnKey = "autonomous_system_number"
		}
		return map[string]any{"isp": name, asnKey: number}, want
	default:
		want.Datacenter, want.Domain = name, name+".example"
		var domain any = want.Domain
		if invalid {
			domain = id
		}
		return map[string]any{"datacenter": name, "domain": domain}, want
	}
}

func assertFuzzPatchLookups(t *testing.T, db *CustomDatabase, narrowIP, wideIP, outside netip.Addr, wantNarrow, wantWide fuzzPatchLookup) {
	t.Helper()
	var actual fuzzPatchLookup
	require.NoError(t, db.Lookup(t.Context(), narrowIP, &actual))
	require.Equal(t, wantNarrow, actual, narrowIP.String())
	actual = fuzzPatchLookup{}
	require.NoError(t, db.Lookup(t.Context(), wideIP, &actual))
	require.Equal(t, wantWide, actual, wideIP.String())
	require.ErrorIs(t, db.Lookup(t.Context(), outside, &actual), utils.ErrNotFound)
}

type fuzzPatchEntry struct {
	name   string
	prefix string
	record map[string]any
}

func writeFuzzPatchArchive(t *testing.T, path string, entries ...fuzzPatchEntry) {
	t.Helper()
	var contents bytes.Buffer
	zipped, err := gzip.NewWriterLevel(&contents, gzip.NoCompression)
	require.NoError(t, err)
	archive := tar.NewWriter(zipped)
	for _, entry := range entries {
		record, err := json.Marshal(map[string]any{entry.prefix: entry.record})
		require.NoError(t, err)
		require.NoError(t, archive.WriteHeader(&tar.Header{
			Name: entry.name, Mode: 0o600, Size: int64(len(record)),
		}))
		_, err = archive.Write(record)
		require.NoError(t, err)
	}
	require.NoError(t, archive.Close())
	require.NoError(t, zipped.Close())
	require.NoError(t, os.WriteFile(path, contents.Bytes(), 0o600))
}
