package mmdb

import (
	"bytes"
	"net/netip"
	"strings"
	"testing"

	"github.com/maxmind/mmdbwriter/mmdbtype"
	"github.com/oschwald/maxminddb-golang/v2"
	"github.com/stretchr/testify/require"
)

func FuzzDataCopierRoundTrip(f *testing.F) {
	f.Add([]byte{}, uint64(0), uint16(0), uint16(0), false)
	f.Add([]byte("München"), uint64(123456), uint16(2043), uint16(12), true)
	f.Add([]byte{0xff, 0x00, 0x7f}, ^uint64(0), uint16(3000), uint16(55), false)

	f.Fuzz(func(t *testing.T, payload []byte, number uint64, paddingSize, cut uint16, reverse bool) {
		payload = payload[:min(len(payload), 64)]
		padding := int(paddingSize) % 4096
		var source, destination bytes.Buffer

		writeFuzzMMDBValue(t, &source, mmdbtype.Bytes(make([]byte, padding)))
		name := writeFuzzMMDBValue(t, &source, mmdbtype.String(strings.ToValidUTF8(string(payload), "�")))
		shared := writeFuzzMMDBValue(t, &source, mmdbtype.Map{
			"name": mmdbtype.Pointer(name),
			"data": mmdbtype.Slice{mmdbtype.Bytes(payload), mmdbtype.Uint64(number), mmdbtype.Bool(number&1 != 0)},
		})
		first := writeFuzzMMDBValue(t, &source, mmdbtype.Map{
			"shared":   mmdbtype.Pointer(shared),
			"repeated": mmdbtype.Slice{mmdbtype.Pointer(shared), mmdbtype.Pointer(name)},
		})
		last := writeFuzzMMDBValue(t, &source, mmdbtype.Map{
			"nested": mmdbtype.Map{"shared": mmdbtype.Pointer(shared), "id": mmdbtype.Int32(number)},
			"name":   mmdbtype.Pointer(name),
		})
		sourceRaw, sourceReader := openFuzzMMDB(t, source.Bytes(), []uint32{0, name, shared, first, last})
		copier, err := NewDataCopier(sourceRaw, sourceReader.Metadata)
		require.NoError(t, err)

		// Shift the destination offsets so source pointers cannot work unchanged.
		writeFuzzMMDBValue(t, &destination, mmdbtype.Bytes(make([]byte, (padding+2048)%4096)))
		sourceOffsets := []uint32{first, last}
		if reverse {
			sourceOffsets[0], sourceOffsets[1] = sourceOffsets[1], sourceOffsets[0]
		}
		destinationOffsets := []uint32{0}
		for _, sourceOffset := range sourceOffsets {
			wantOffset := uint32(destination.Len())
			copiedOffset, err := copier.CopyRecord(&destination, uintptr(sourceOffset))
			require.NoError(t, err)
			require.Equal(t, wantOffset, copiedOffset)
			destinationOffsets = append(destinationOffsets, copiedOffset)

			wantSize := destination.Len()
			cachedOffset, err := copier.CopyRecord(&destination, uintptr(sourceOffset))
			require.NoError(t, err)
			require.Equal(t, copiedOffset, cachedOffset)
			require.Equal(t, wantSize, destination.Len())
		}
		_, destinationReader := openFuzzMMDB(t, destination.Bytes(), destinationOffsets)
		for i, sourceOffset := range sourceOffsets {
			var want, got any
			require.NoError(t, sourceReader.LookupOffset(uintptr(sourceOffset)).Decode(&want))
			require.NoError(t, destinationReader.LookupOffset(uintptr(destinationOffsets[i+1])).Decode(&got))
			require.Equal(t, want, got)
		}

		// Every possible cut in the final record leaves that record incomplete.
		truncatedSize := int(last) + int(cut)%(source.Len()-int(last))
		truncated := DataCopier{
			decoder: Decoder{Buffer: source.Bytes()[:truncatedSize]},
			offsets: make(map[uint]uint32),
		}
		var discarded bytes.Buffer
		_, err = truncated.CopyRecord(&discarded, uintptr(last))
		require.Error(t, err)
	})
}

func writeFuzzMMDBValue(t *testing.T, data *bytes.Buffer, value mmdbtype.DataType) uint32 {
	t.Helper()
	offset := uint32(data.Len())
	_, err := value.WriteTo(valueWriter{data})
	require.NoError(t, err)
	return offset
}

func openFuzzMMDB(t *testing.T, data []byte, offsets []uint32) ([]byte, *maxminddb.Reader) {
	t.Helper()
	tree := NewSearchTree(searchTreeTestMetadata(6, 24), 1)
	for i, offset := range offsets {
		ip := netip.AddrFrom16([16]byte{0: 0x20, 15: byte(i)})
		tree.InsertPrefix(netip.PrefixFrom(ip, 128), offset)
	}
	raw, err := tree.Encode(data)
	require.NoError(t, err)
	reader, err := maxminddb.OpenBytes(raw)
	require.NoError(t, err)
	require.NoError(t, reader.Verify())
	return raw, reader
}
