package mmdb

import (
	"bytes"
	"fmt"
	"math"
	"unicode/utf8"

	"github.com/maxmind/mmdbwriter/mmdbtype"
	"github.com/oschwald/maxminddb-golang/v2"
)

const DataSectionSeparatorSize = 16

// DataCopier copies referenced records only and relocates their internal pointers.
// The offset cache belongs to one source data section and one destination.
type DataCopier struct {
	decoder Decoder
	offsets map[uint]uint32
}

func NewDataCopier(raw []byte, metadata maxminddb.Metadata) (*DataCopier, error) {
	end := bytes.LastIndex(raw, metadataStartMarker)
	start := uint64(metadata.NodeCount)*uint64(metadata.RecordSize/4) + DataSectionSeparatorSize
	if end < 0 || start > uint64(end) {
		return nil, fmt.Errorf("invalid MMDB data section")
	}
	return &DataCopier{
		decoder: Decoder{Buffer: raw[start:end]},
		offsets: make(map[uint]uint32),
	}, nil
}

func (c *DataCopier) Size() int {
	return len(c.decoder.Buffer)
}

func (c *DataCopier) CopyRecord(dst *bytes.Buffer, offset uintptr) (uint32, error) {
	return c.copyAt(valueWriter{dst}, uint(offset), 0)
}

func (c *DataCopier) copyAt(dst valueWriter, offset uint, depth int) (uint32, error) {
	if relocated, ok := c.offsets[offset]; ok {
		return relocated, nil
	}

	if uint64(dst.Len()) > math.MaxUint32 {
		return 0, fmt.Errorf("MMDB data section is too large")
	}

	relocated := uint32(dst.Len())
	if _, err := c.copyValue(dst, offset, depth, false); err != nil {
		return 0, err
	}

	c.offsets[offset] = relocated
	return relocated, nil
}

func (c *DataCopier) copyValue(dst valueWriter, offset uint, depth int, mapKey bool) (uint, error) {
	if depth >= maximumDataStructureDepth {
		return 0, fmt.Errorf("MMDB data exceeds maximum depth")
	}

	kind, size, payload, err := c.decoder.decodeCtrlData(offset)
	if err != nil {
		return 0, err
	}
	// A pointer's low five bits encode its width and high bits, not a length.
	if kind == _Pointer {
		target, next, err := c.decoder.decodePointer(size, payload)
		if err != nil {
			return 0, err
		}
		if mapKey {
			if err := c.decoder.validateMapKeyTarget(target, depth+1); err != nil {
				return 0, err
			}
		}

		if relocated, ok := c.offsets[target]; ok {
			_, err = mmdbtype.Pointer(relocated).WriteTo(dst)
		} else {
			// Inline the first reference so every complete top-level value is
			// reachable from the exported tree.
			_, err = c.copyAt(dst, target, depth+1)
		}

		return next, err
	}
	if mapKey && kind != _String {
		return 0, fmt.Errorf("invalid MMDB map key at offset %d", offset)
	}

	validSize := true
	switch kind {
	case _Map, _Slice:
		children := size
		if kind == _Map {
			children *= 2
		}
		_, _ = dst.Write(c.decoder.Buffer[offset:payload])
		for i := range children {
			payload, err = c.copyValue(dst, payload, depth+1, kind == _Map && i%2 == 0)
			if err != nil {
				return 0, err
			}
		}
		return payload, nil
	case _Bool:
		validSize = size <= 1
	case _Float32:
		validSize = size == 4
	case _Float64:
		validSize = size == 8
	case _Uint16:
		validSize = size <= 2
	case _Uint32, _Int32:
		validSize = size <= 4
	case _Uint64:
		validSize = size <= 8
	case _Uint128:
		validSize = size <= 16
	case _String, _Bytes:
	default:
		return 0, fmt.Errorf("unsupported MMDB data type %d", kind)
	}

	if !validSize {
		return 0, fmt.Errorf("invalid MMDB size %d for data type %d at offset %d", size, kind, offset)
	}
	if kind == _Bool {
		size = 0
	}
	end := payload + size
	if end > uint(len(c.decoder.Buffer)) {
		return 0, fmt.Errorf("MMDB value at offset %d is truncated", offset)
	}
	if kind == _String && !utf8.Valid(c.decoder.Buffer[payload:end]) {
		return 0, fmt.Errorf("invalid UTF-8 in MMDB string at offset %d", offset)
	}

	_, _ = dst.Write(c.decoder.Buffer[offset:end])
	return end, nil
}

// A cached pointer target may have been copied as a value before appearing as a map key.
func (d *Decoder) validateMapKeyTarget(offset uint, depth int) error {
	for ; depth < maximumDataStructureDepth; depth++ {
		if offset >= uint(len(d.Buffer)) {
			return fmt.Errorf("invalid MMDB map key offset %d", offset)
		}

		control := d.Buffer[offset]
		switch dataType(control >> 5) {
		case _String:
			return nil
		case _Pointer:
			target, _, err := d.decodePointer(uint(control&0x1f), offset+1)
			if err != nil {
				return err
			}
			offset = target
		default:
			return fmt.Errorf("invalid MMDB map key at offset %d", offset)
		}
	}

	return fmt.Errorf("MMDB data exceeds maximum depth")
}

type valueWriter struct {
	*bytes.Buffer
}

func (w valueWriter) WriteOrWritePointer(value mmdbtype.DataType) (int64, error) {
	return value.WriteTo(w)
}

func WriteMetadata(dst *bytes.Buffer, metadata maxminddb.Metadata) error {
	description := make(mmdbtype.Map, len(metadata.Description))
	for language, text := range metadata.Description {
		description[mmdbtype.String(language)] = mmdbtype.String(text)
	}

	languages := make(mmdbtype.Slice, len(metadata.Languages))
	for i, language := range metadata.Languages {
		languages[i] = mmdbtype.String(language)
	}

	_, _ = dst.Write(metadataStartMarker)
	_, err := (mmdbtype.Map{
		"binary_format_major_version": mmdbtype.Uint16(2),
		"binary_format_minor_version": mmdbtype.Uint16(0),
		"build_epoch":                 mmdbtype.Uint64(metadata.BuildEpoch),
		"database_type":               mmdbtype.String(metadata.DatabaseType),
		"description":                 description,
		"ip_version":                  mmdbtype.Uint16(metadata.IPVersion),
		"languages":                   languages,
		"node_count":                  mmdbtype.Uint32(metadata.NodeCount),
		"record_size":                 mmdbtype.Uint16(metadata.RecordSize),
	}).WriteTo(valueWriter{dst})

	return err
}
