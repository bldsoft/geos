package maxmind

import (
	"bytes"
	"encoding/csv"
	"iter"
	"net/netip"
	"testing"
	"testing/quick"

	"github.com/bldsoft/geos/pkg/entity"
	"github.com/oschwald/maxminddb-golang/v2"
	"github.com/stretchr/testify/require"
	"go4.org/netipx"
)

func TestOverlayNetworkSpansMatchesPerIPPrecedence(t *testing.T) {
	records := mustDatabasePatch(t, `{
		"198.18.0.1/32": {"city": {"geoNameID": 1}},
		"198.18.0.2/32": {"city": {"geoNameID": 2}},
		"198.18.0.3/32": {"city": {"geoNameID": 3}}
	}`)
	var values [4]maxminddb.Result
	byOffset := make(map[uintptr]byte)
	for id := byte(1); id < 4; id++ {
		values[id] = records.db.Lookup(netip.AddrFrom4([4]byte{198, 18, 0, id}))
		require.True(t, values[id].Found())
		byOffset[values[id].Offset()] = id
	}

	type coverage [32]byte
	spans := func(addresses coverage) iter.Seq2[networkSpan, error] {
		return func(yield func(networkSpan, error) bool) {
			for first := 0; first < len(addresses); {
				id := addresses[first] % 4
				end := first + 1
				for end < len(addresses) && addresses[end]%4 == id {
					end++
				}
				if id != 0 {
					from := netip.AddrFrom4([4]byte{198, 18, 1, byte(first)})
					to := netip.AddrFrom4([4]byte{198, 18, 1, byte(end - 1)})
					if !yield(networkSpan{IPRange: netipx.IPRangeFrom(from, to), Result: values[id]}, nil) {
						return
					}
				}
				first = end
			}
		}
	}

	require.NoError(t, quick.Check(func(base, patch coverage) bool {
		var actual coverage
		last := -1
		for span, err := range overlayNetworkSpans(spans(base), spans(patch)) {
			if err != nil {
				return false
			}
			from, to := int(span.From().As4()[3]), int(span.To().As4()[3])
			id, ok := byOffset[span.Offset()]
			if !ok || from <= last || to < from || to >= len(actual) {
				return false
			}
			for i := from; i <= to; i++ {
				actual[i] = id
			}
			last = to
		}
		for i, baseValue := range base {
			want := patch[i] % 4
			if want == 0 {
				want = baseValue % 4
			}
			if actual[i] != want {
				return false
			}
		}
		return true
	}, &quick.Config{MaxCount: 500}))
}

func TestPatchedCSVAgreesWithMergedMMDB(t *testing.T) {
	ctx := t.Context()
	basePatch := mustDatabasePatch(t, `{
		"198.18.0.0/29": {"city": {"geoNameID": 10}},
		"198.18.0.8/30": {"city": {"geoNameID": 20}},
		"255.255.255.252/30": {"city": {"geoNameID": 25}},
		"::1:0:0/124": {"city": {"geoNameID": 26}},
		"2001:db8::/125": {"city": {"geoNameID": 40}}
	}`)
	first := mustDatabasePatch(t, `{
		"198.18.0.4/30": {"city": {"geoNameID": 30}},
		"198.18.0.8/29": {"city": {"geoNameID": 31}},
		"255.255.255.254/31": {"city": {"geoNameID": 33}},
		"::1:0:0/126": {"city": {"geoNameID": 34}},
		"2001:db8::4/126": {"city": {"geoNameID": 50}}
	}`)
	second := mustDatabasePatch(t, `{
		"198.18.0.6/31": {"city": {"geoNameID": 32}},
		"2001:db8::/124": {"city": {"geoNameID": 60}}
	}`)

	base := &MaxmindDatabase{}
	basePatch.db.Metadata.DatabaseType = "GeoIP2-City"
	base.reader.Store(basePatch.db)
	base.dbRaw.Store(&basePatch.dbRaw)
	custom := &CustomDatabase{}
	custom.base.Store(NewMultiMaxMindDB(first, second))
	patched := NewPatchedDatabase(base).SetCustom(custom)

	var data bytes.Buffer
	require.NoError(t, NewCSVDumper[entity.City](patched).WriteCSVTo(ctx, &data))
	require.Zero(t, patched.mergeCount.Load(), "CSV export should skip the full MMDB merge")
	require.Zero(t, custom.db().mergeCount.Load(), "CSV export should skip the patch-only merge too")
	rows, err := csv.NewReader(&data).ReadAll()
	require.NoError(t, err)
	require.Equal(t, []string{"network", "city_geoname_id"}, rows[0][:2])

	reference := NewMultiMaxMindDB(base, custom)
	merged, err := reference.Reader(ctx)
	require.NoError(t, err)
	blocks := []string{"198.18.0.0/27", "255.255.255.248/29", "::1:0:0/123", "2001:db8::/123"}
	for _, blockString := range blocks {
		block := netip.MustParsePrefix(blockString)
		for ip := block.Addr(); block.Contains(ip); ip = ip.Next() {
			var actual []string
			for _, row := range rows[1:] {
				if netip.MustParsePrefix(row[0]).Contains(ip) {
					actual = append(actual, row[1])
				}
			}
			match := merged.Lookup(ip)
			require.NoError(t, match.Err())
			if !match.Found() {
				require.Empty(t, actual, "IP %s", ip)
				continue
			}
			var city entity.City
			require.NoError(t, match.Decode(&city))
			_, fields, err := city.MarshalCSV()
			require.NoError(t, err)
			require.Equal(t, []string{fields[0]}, actual, "IP %s", ip)
		}
	}
}
