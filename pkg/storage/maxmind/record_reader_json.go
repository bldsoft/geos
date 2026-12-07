package maxmind

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"slices"

	"github.com/bldsoft/geos/pkg/entity"
	"github.com/maxmind/mmdbwriter/mmdbtype"
)

type JSONRecordReader struct {
	records    []MMDBRecord
	currentIdx int
}

type PatchEntity interface {
	ToMMDBType() mmdbtype.Map
}

type PatchDecoder interface {
	Decode(json.RawMessage) (mmdbtype.Map, error)
}

// JSONPatchDecoder decodes a JSON patch record for a particular database schema.
type JSONPatchDecoder[T PatchEntity] struct{}

func (JSONPatchDecoder[T]) Decode(data json.RawMessage) (mmdbtype.Map, error) {
	var record T
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, err
	}
	return record.ToMMDBType(), nil
}

func NewJSONRecordReader(r io.Reader) (*JSONRecordReader, error) {
	reader := &JSONRecordReader{}
	if err := reader.load(r, JSONPatchDecoder[entity.City]{}); err != nil {
		return nil, err
	}
	return reader, nil
}

func (r *JSONRecordReader) load(input io.Reader, decoder PatchDecoder) error {
	var entries map[string]json.RawMessage
	if err := json.NewDecoder(input).Decode(&entries); err != nil {
		return err
	}
	records := make([]MMDBRecord, 0, len(entries))
	for _, key := range slices.Sorted(maps.Keys(entries)) {
		prefix, err := netip.ParsePrefix(key)
		if err != nil {
			return err
		}
		record, err := decoder.Decode(entries[key])
		if err != nil {
			return fmt.Errorf("decode patch for %s: %w", key, err)
		}
		records = append(records, MMDBRecord{Network: prefix.Masked(), Data: record})
	}
	slices.SortStableFunc(records, func(a, b MMDBRecord) int {
		return cmp.Compare(a.Network.Bits(), b.Network.Bits())
	})
	r.records = records
	r.currentIdx = 0
	return nil
}

func (r *JSONRecordReader) ReadMMDBRecord() (record MMDBRecord, err error) {
	if r.currentIdx >= len(r.records) {
		return record, io.EOF
	}
	rec := r.records[r.currentIdx]
	r.currentIdx++
	return rec, nil
}
