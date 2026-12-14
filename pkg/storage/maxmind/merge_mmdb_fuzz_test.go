package maxmind

import (
	"iter"
	"net/netip"
	"strings"
	"testing"

	"github.com/oschwald/maxminddb-golang/v2"
	"github.com/stretchr/testify/require"
	"go4.org/netipx"
)

func FuzzMergedPatchSpans(f *testing.F) {
	recordReader, err := NewJSONRecordReader(strings.NewReader(`{
		"198.18.0.1/32": {"city": {"geoNameID": 1}},
		"198.18.0.2/32": {"city": {"geoNameID": 2}},
		"198.18.0.3/32": {"city": {"geoNameID": 3}}
	}`))
	require.NoError(f, err)
	db, err := NewDatabasePatch(recordReader)
	require.NoError(f, err)
	var records [4]maxminddb.Result
	byOffset := make(map[uintptr]byte)
	for id := byte(1); id < 4; id++ {
		result := db.db.Lookup(netip.AddrFrom4([4]byte{198, 18, 0, id}))
		require.True(f, result.Found())
		records[id] = result
		byOffset[result.Offset()] = id
	}
	require.Len(f, byOffset, len(records)-1)

	const windowSize = 16
	starts := [...]netip.Addr{
		netip.MustParseAddr("::"),
		netip.MustParseAddr("::ffff:fff8"), // straddles the end of IPv4 space in MMDB order
		netip.MustParseAddr("2001:db8::fff8"),
		netip.MustParseAddr("ffff:ffff:ffff:ffff:ffff:ffff:ffff:fff0"),
	}
	type position struct {
		window int
		index  int
	}
	var addresses [len(starts)][windowSize]netip.Addr
	positions := make(map[netip.Addr]position)
	for window, start := range starts {
		ip := start
		for i := range windowSize {
			addresses[window][i] = ip
			positions[ip] = position{window, i}
			ip = ip.Next()
		}
	}

	type coverage [len(starts)][windowSize]byte
	spans := func(layer coverage, source int) iter.Seq2[networkSpan, error] {
		return func(yield func(networkSpan, error) bool) {
			for window, values := range layer {
				for start := 0; start < len(values); {
					id := values[start]
					end := start + 1
					for end < len(values) && values[end] == id {
						end++
					}
					if id != 0 {
						span := networkSpan{
							IPRange: netipx.IPRangeFrom(addresses[window][start], addresses[window][end-1]),
							Result:  records[id],
							source:  source,
						}
						if !yield(span, nil) {
							return
						}
					}
					start = end
				}
			}
		}
	}

	f.Add(uint8(0), []byte{})
	// Each five-byte operation selects a layer, window, two endpoints, and record.
	f.Add(uint8(2), []byte{
		0, 0, 0, 15, 1, // base starts at the lowest address
		0, 1, 1, 14, 1, // base crosses the IPv4 boundary
		1, 1, 4, 10, 2,
		2, 1, 6, 6, 3,
		3, 1, 7, 9, 1,
		0, 2, 0, 15, 2,
		2, 2, 4, 13, 3,
		1, 3, 14, 15, 2, // patch reaches the highest address
	})
	f.Add(uint8(6), []byte{
		1, 1, 2, 3, 2,
		4, 1, 0, 15, 3, // later patch covers the earlier patch entirely
		7, 1, 5, 6, 1,
		0, 3, 0, 5, 2,
	})

	type winner struct {
		source int
		record byte
	}
	f.Fuzz(func(t *testing.T, patchCount uint8, operations []byte) {
		layers := make([]coverage, 2+int(patchCount%8))
		for i := 0; i < min(len(operations)/5, 64); i++ {
			op := operations[5*i : 5*(i+1)]
			layer := int(op[0]) % len(layers)
			window := int(op[1]) % len(starts)
			from, to := int(op[2])%windowSize, int(op[3])%windowSize
			for index := min(from, to); index <= max(from, to); index++ {
				layers[layer][window][index] = op[4] % byte(len(records))
			}
		}
		patches := make(patchSpanLayers, 0, len(layers)-1)
		for source, layer := range layers[1:] {
			patches = append(patches, spans(layer, source+1))
		}

		var actual [len(starts)][windowSize]winner
		var previousEnd netip.Addr
		for span, err := range overlayNetworkSpans(spans(layers[0], 0), patches.merged()) {
			require.NoError(t, err)
			from, startKnown := positions[span.From()]
			to, endKnown := positions[span.To()]
			if !startKnown || !endKnown || from.window != to.window || from.index > to.index {
				t.Fatalf("span extends outside a probe window: %v", span.IPRange)
			}
			if previousEnd.IsValid() && !previousEnd.Less(span.From()) {
				t.Fatalf("span %v overlaps or precedes the previous end %v", span.IPRange, previousEnd)
			}
			record, known := byOffset[span.Offset()]
			if !known || !span.Found() {
				t.Fatalf("unknown result for span %v at offset %d", span.IPRange, span.Offset())
			}
			for index := from.index; index <= to.index; index++ {
				actual[from.window][index] = winner{span.source, record}
			}
			previousEnd = span.To()
		}

		for window, values := range actual {
			for index, got := range values {
				var want winner
				for source, layer := range layers {
					if record := layer[window][index]; record != 0 {
						want = winner{source, record}
					}
				}
				if got != want {
					t.Fatalf("%v: got source and record %v, want %v", addresses[window][index], got, want)
				}
			}
		}
	})
}
