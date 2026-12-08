package mmdb

import (
	"bytes"
	"net/netip"
	"slices"
	"testing"

	"github.com/maxmind/mmdbwriter/mmdbtype"
	"github.com/oschwald/maxminddb-golang/v2"
	"github.com/stretchr/testify/require"
	"go4.org/netipx"
)

func TestSearchTreePromotes24BitReferences(t *testing.T) {
	const recordLimit = 1 << 24
	const paddingRecords = 32
	tree := NewSearchTree(searchTreeTestMetadata(4, 24), 1)
	data := valueWriter{&bytes.Buffer{}}
	data.Grow(recordLimit + 1024)
	_, err := (mmdbtype.Map{"id": mmdbtype.Uint32(1)}).WriteTo(data)
	require.NoError(t, err)
	// Split the padding across reachable records to stay within the reader's per-record limit.
	padding := mmdbtype.Bytes(make([]byte, recordLimit/paddingRecords))
	for i := range paddingRecords {
		address := netip.AddrFrom16([16]byte{12: 64, 13: byte(i)})
		tree.InsertPrefix(netip.PrefixFrom(address, 112), uint32(data.Len()))
		_, err := padding.WriteTo(data)
		require.NoError(t, err)
	}
	highOffset := uint32(data.Len())
	_, err = (mmdbtype.Map{"id": mmdbtype.Uint32(2)}).WriteTo(data)
	require.NoError(t, err)

	// Place the high reference on each side of a node to exercise both nibbles.
	testCases := []struct {
		prefix string
		ip     string
		offset uint32
		id     uint32
	}{
		{"::/98", "0.0.0.0", highOffset, 2},
		{"::40ff:0/112", "64.255.0.0", 0, 1},
		{"::8000:0/98", "128.0.0.0", 0, 1},
		{"::c000:0/98", "255.255.255.255", highOffset, 2},
	}
	for _, testCase := range testCases {
		tree.InsertPrefix(netip.MustParsePrefix(testCase.prefix), testCase.offset)
	}
	reader := encodeSearchTreeForTest(t, tree, data.Bytes())
	require.Equal(t, uint(28), reader.Metadata.RecordSize)
	for _, testCase := range testCases {
		var id uint32
		require.NoError(t, reader.Lookup(netip.MustParseAddr(testCase.ip)).DecodePath(&id, "id"))
		require.Equal(t, testCase.id, id, testCase.ip)
	}
}

const fuzzTreePrefixSize = 18 // Address family, prefix length, and 16 address bytes.

func FuzzSearchTreeRoundTrip(f *testing.F) {
	f.Add(true, uint8(0), []byte{})
	f.Add(true, uint8(0), searchTreeSeed("0.0.0.0/0"))
	f.Add(false, uint8(1), searchTreeSeed("::/0"))
	f.Add(false, uint8(1), searchTreeSeed("198.18.0.1/32", "198.18.0.2/31", "2001:db8::1/128", "2001:db8::2/127"))
	f.Add(true, uint8(2), searchTreeSeed("255.255.255.255/32", "128.0.0.0/2", "0.0.0.0/32"))

	f.Fuzz(func(t *testing.T, ipv4Only bool, format uint8, input []byte) {
		ipVersion := uint(6)
		if ipv4Only {
			ipVersion = 4
		}
		recordSize := []uint{24, 28, 32}[format%3]
		tree := NewSearchTree(searchTreeTestMetadata(ipVersion, recordSize), 1)
		data := valueWriter{&bytes.Buffer{}}
		var prefixes []netip.Prefix
		ipv4Space := netip.MustParsePrefix("::/96")
		probes := []netip.Addr{netip.IPv6Unspecified(), netip.MustParseAddr("::ffff:ffff"), netip.MustParseAddr("2001:db8::1")}
		for i := 0; i < min(len(input)/fuzzTreePrefixSize, 16); i++ {
			item := input[i*fuzzTreePrefixSize : (i+1)*fuzzTreePrefixSize]
			address := [16]byte(item[2:])
			bits := int(item[1]) % 129
			if ipv4Only || item[0]&1 != 0 {
				clear(address[:12])
				bits = 96 + int(item[1])%33
			}
			ip := netip.AddrFrom16(address)
			prefix := netip.PrefixFrom(ip, bits).Masked()
			if slices.ContainsFunc(prefixes, prefix.Overlaps) {
				continue
			}
			prefixes = append(prefixes, prefix)
			tree.InsertPrefix(prefix, uint32(data.Len()))
			_, err := mmdbtype.Uint32(len(prefixes)).WriteTo(data)
			require.NoError(t, err)
			last := netipx.PrefixLastIP(prefix)
			probes = append(probes, ip, prefix.Addr().Prev(), prefix.Addr(), last, last.Next())
		}

		reader := encodeSearchTreeForTest(t, tree, data.Bytes())
		require.Equal(t, recordSize, reader.Metadata.RecordSize)
		require.Equal(t, ipVersion, reader.Metadata.IPVersion)
		for _, probe := range probes {
			if !probe.IsValid() {
				continue
			}
			ip := probe
			if ipv4Space.Contains(probe) {
				address := probe.As16()
				ip = netip.AddrFrom4([4]byte(address[12:]))
			} else if ipv4Only {
				continue
			}
			var want uint32
			for i, prefix := range prefixes {
				if prefix.Contains(probe) {
					want = uint32(i + 1)
					break
				}
			}
			result := reader.Lookup(ip)
			require.NoError(t, result.Err(), "%s", ip)
			require.Equal(t, want != 0, result.Found(), "%s", ip)
			if result.Found() {
				var got uint32
				require.NoError(t, result.Decode(&got), "%s", ip)
				require.Equal(t, want, got, "%s", ip)
			}
		}
	})
}

func searchTreeSeed(prefixes ...string) []byte {
	seed := make([]byte, 0, len(prefixes)*fuzzTreePrefixSize)
	for _, text := range prefixes {
		prefix := netip.MustParsePrefix(text)
		var family byte
		if prefix.Addr().Is4() {
			family = 1
		}
		address := prefix.Addr().As16()
		seed = append(seed, family, byte(prefix.Bits()))
		seed = append(seed, address[:]...)
	}
	return seed
}

func searchTreeTestMetadata(ipVersion, recordSize uint) maxminddb.Metadata {
	return maxminddb.Metadata{
		DatabaseType:             "GeoIP-Test",
		Description:              map[string]string{"en": "Search tree test database"},
		BinaryFormatMajorVersion: 2,
		IPVersion:                ipVersion,
		RecordSize:               recordSize,
	}
}

func encodeSearchTreeForTest(t *testing.T, tree *SearchTree, data []byte) *maxminddb.Reader {
	t.Helper()
	raw, err := tree.Encode(data)
	require.NoError(t, err)
	reader, err := maxminddb.OpenBytes(raw)
	require.NoError(t, err)
	require.NoError(t, reader.Verify())
	return reader
}
