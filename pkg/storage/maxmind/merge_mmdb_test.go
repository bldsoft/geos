package maxmind

import (
	"bytes"
	"fmt"
	"net/netip"
	"testing"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
	"github.com/oschwald/maxminddb-golang/v2"
	"github.com/stretchr/testify/require"
)

func TestMergedMMDBRelocatesSharedData(t *testing.T) {
	shared := mmdbtype.Map{"names": mmdbtype.Map{"en": mmdbtype.String("A shared territory name")}}
	for _, recordSize := range []int{24, 28, 32} {
		t.Run(fmt.Sprint(recordSize), func(t *testing.T) {
			tree, err := mmdbwriter.New(mmdbwriter.Options{
				DatabaseType: "GeoIP2-City", RecordSize: recordSize, IncludeReservedNetworks: true,
			})
			require.NoError(t, err)
			for i, prefix := range []string{"198.18.0.0/25", "198.18.0.128/25", "2001:db8::/32"} {
				record := mmdbtype.Map{
					"country":      shared,
					"subdivisions": mmdbtype.Slice{shared},
					"city":         mmdbtype.Map{"geoname_id": mmdbtype.Uint32(100 + i)},
				}
				require.NoError(t, tree.Insert(prefixToNetIPNet(netip.MustParsePrefix(prefix)), record))
			}
			var raw bytes.Buffer
			_, err = tree.WriteTo(&raw)
			require.NoError(t, err)
			baseBytes := raw.Bytes()
			baseReader, err := maxminddb.OpenBytes(baseBytes)
			require.NoError(t, err)
			base := &MaxmindDatabase{}
			base.reader.Store(baseReader)
			base.dbRaw.Store(&baseBytes)
			patch := csvTestDatabase(t, "GeoIP2-City", 6, map[string]mmdbtype.Map{
				"198.18.0.0/25":     {"label": mmdbtype.String("replacement")},
				"2001:db8:0:1::/64": {"label": mmdbtype.String("IPv6 patch")},
			})

			db := NewMultiMaxMindDB(base, patch)
			exported, err := db.Reader(t.Context())
			require.NoError(t, err)
			require.NoError(t, exported.Verify())
			require.Equal(t, uint(recordSize), exported.Metadata.RecordSize)
			for _, textIP := range []string{"198.18.0.1", "198.18.0.128", "2001:db8::1", "2001:db8:0:1::1", "2001:db8:0:2::1"} {
				ip := netip.MustParseAddr(textIP)
				var live, binary map[string]any
				require.NoError(t, db.Lookup(t.Context(), ip, &live))
				require.NoError(t, exported.Lookup(ip).Decode(&binary))
				require.Equal(t, live, binary, textIP)
			}
			require.False(t, exported.Lookup(netip.MustParseAddr("198.18.1.1")).Found())
		})
	}
}

func TestMergedMMDBKeepsIPv4Format(t *testing.T) {
	base := csvTestDatabase(t, "GeoIP2-ISP", 4, map[string]mmdbtype.Map{
		"198.18.0.0/24": {"isp": mmdbtype.String("base")},
	})
	patch := csvTestDatabase(t, "GeoIP2-ISP", 6, map[string]mmdbtype.Map{
		"::/95": {"isp": mmdbtype.String("patch")},
	})
	merged, err := NewMultiMaxMindDB(base, patch).Reader(t.Context())
	require.NoError(t, err)
	require.NoError(t, merged.Verify())
	require.Equal(t, uint(4), merged.Metadata.IPVersion)
	for _, textIP := range []string{"0.0.0.0", "198.18.0.1", "255.255.255.255"} {
		var got map[string]string
		require.NoError(t, merged.Lookup(netip.MustParseAddr(textIP)).Decode(&got))
		require.Equal(t, "patch", got["isp"])
	}
	require.Error(t, merged.Lookup(netip.MustParseAddr("2001:db8::1")).Err())
}

func TestMergedMMDBOverlappingPatchLayers(t *testing.T) {
	ranges := []struct {
		prefix string
		isp    string
	}{
		{"198.18.0.0/24", "base"},
		{"198.18.0.0/25", "first"},
		{"198.18.0.64/26", "second"},
		{"198.18.0.96/27", "last"},
	}
	databases := make([]Database, 0, len(ranges))
	for _, network := range ranges {
		databases = append(databases, csvTestDatabase(t, "GeoIP2-ISP", 6, map[string]mmdbtype.Map{
			network.prefix: {"isp": mmdbtype.String(network.isp)},
		}))
	}
	exported, err := NewMultiMaxMindDB(databases...).Reader(t.Context())
	require.NoError(t, err)
	require.NoError(t, exported.Verify())

	for addr, want := range map[string]string{
		"198.18.0.63":  "first",
		"198.18.0.64":  "second",
		"198.18.0.95":  "second",
		"198.18.0.96":  "last",
		"198.18.0.127": "last",
		"198.18.0.128": "base",
	} {
		var record map[string]string
		require.NoError(t, exported.Lookup(netip.MustParseAddr(addr)).Decode(&record))
		require.Equal(t, want, record["isp"], addr)
	}
}
