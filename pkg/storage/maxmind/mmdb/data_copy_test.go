package mmdb

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDataCopierRejectsMalformedRecords(t *testing.T) {
	tests := []struct {
		name string
		data string
		want string
	}{
		{"boolean size", "\x02\x07", "invalid MMDB size 2"},
		{"float32 size", "\x03\x08abc", "invalid MMDB size 3"},
		{"float64 size", "\x67abcdefg", "invalid MMDB size 7"},
		{"uint16 size", "\xa3abc", "invalid MMDB size 3"},
		{"uint32 size", "\xc5abcde", "invalid MMDB size 5"},
		{"int32 size", "\x05\x01abcde", "invalid MMDB size 5"},
		{"uint64 size", "\x09\x02abcdefghi", "invalid MMDB size 9"},
		{"uint128 size", "\x11\x03abcdefghijklmnopq", "invalid MMDB size 17"},
		{"invalid string", "\x41\xff", "invalid UTF-8"},
		{"non-string map key", "\xe1\xa0\xa0", "invalid MMDB map key"},
		{"map key pointing to a non-string", "\xe1\x20\x04\xa0\xa0", "invalid MMDB map key"},
		{"unknown extended type", "\x00\xfa", "unsupported MMDB data type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			copier := DataCopier{
				decoder: Decoder{Buffer: []byte(tt.data)},
				offsets: make(map[uint]uint32),
			}
			var data bytes.Buffer
			_, err := copier.CopyRecord(&data, 0)
			require.ErrorContains(t, err, tt.want)
		})
	}
}
