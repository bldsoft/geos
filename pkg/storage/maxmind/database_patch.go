package maxmind

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bldsoft/geos/pkg/entity"
	"github.com/bldsoft/geos/pkg/storage/source"
	"github.com/bldsoft/geos/pkg/utils"
	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/inserter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
	"github.com/oschwald/maxminddb-golang/v2"
)

type MMDBRecord struct {
	Network netip.Prefix
	Data    mmdbtype.Map
}

type MMDBRecordReader interface {
	ReadMMDBRecord() (MMDBRecord, error)
}

type DatabasePatch struct {
	tree  *mmdbwriter.Tree
	dbRaw []byte
	db    *maxminddb.Reader
}

func NewDatabasePatchesFromTarGz(file *source.TSUpdatableFile) ([]Database, error) {
	db := &CustomDatabase{source: file, decoder: JSONPatchDecoder[entity.City]{}}
	return db.loadPatchArchive(context.Background())
}

func (db *CustomDatabase) loadPatchArchive(ctx context.Context) ([]Database, error) {
	r, err := db.source.Reader(ctx)
	if err != nil {
		return nil, err
	}
	defer r.Close()

	contents, err := utils.UnpackTarGz(r)
	if err != nil {
		return nil, err
	}
	version, err := db.source.Version(ctx)
	if err != nil {
		return nil, err
	}

	patches := make([]Database, 0, len(contents))
	// Later names take precedence, regardless of the archive's packing order.
	for _, name := range slices.Sorted(maps.Keys(contents)) {
		if !strings.EqualFold(filepath.Ext(name), ".json") {
			return nil, fmt.Errorf("archive entry %q: %w", name, utils.ErrUnknownFormat)
		}
		patch, err := db.buildJSONPatch(bytes.NewReader(contents[name]))
		if err != nil {
			return nil, fmt.Errorf("archive entry %q: %w", name, err)
		}
		meta := patch.db.Metadata
		meta.Description = map[string]string{"en": fmt.Sprintf("path = %s", name)}
		meta.BuildEpoch = uint(version.Time().Unix())
		patches = append(patches, patch.WithMetadata(meta))
	}
	return patches, nil
}

func NewDatabasePatchFromJSON(file *source.TSUpdatableFile) (*DatabasePatch, error) {
	db := &CustomDatabase{source: file, decoder: JSONPatchDecoder[entity.City]{}}
	return db.loadJSONPatch(context.Background())
}

func (db *CustomDatabase) loadJSONPatch(ctx context.Context) (*DatabasePatch, error) {
	r, err := db.source.Reader(ctx)
	if err != nil {
		return nil, err
	}
	defer r.Close()

	patch, err := db.buildJSONPatch(r)
	if err != nil {
		return nil, err
	}
	ver, err := db.source.Version(ctx)
	if err != nil {
		return nil, err
	}
	meta := patch.db.Metadata
	meta.BuildEpoch = uint(ver.Time().Unix())
	return patch.WithMetadata(meta), nil
}

func (db *CustomDatabase) buildJSONPatch(r io.Reader) (*DatabasePatch, error) {
	var records JSONRecordReader
	if err := records.load(r, db.decoder); err != nil {
		return nil, err
	}
	return NewDatabasePatch(&records)
}

func NewDatabasePatch(reader MMDBRecordReader) (*DatabasePatch, error) {
	tree, err := mmdbwriter.New(mmdbwriter.Options{IncludeReservedNetworks: true})
	if err != nil {
		return nil, err
	}

	for {
		rec, err := reader.ReadMMDBRecord()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if err := tree.InsertFunc(prefixToNetIPNet(rec.Network), inserter.TopLevelMergeWith(rec.Data)); err != nil {
			return nil, err
		}
	}

	var buf bytes.Buffer
	if _, err := tree.WriteTo(&buf); err != nil {
		return nil, err
	}
	data := buf.Bytes()
	db, err := maxminddb.OpenBytes(data)
	if err != nil {
		return nil, err
	}
	return &DatabasePatch{
		tree:  tree,
		dbRaw: data,
		db:    db,
	}, nil
}

func (db *DatabasePatch) WithMetadata(meta maxminddb.Metadata) *DatabasePatch {
	db.db.Metadata = meta
	return db
}

func (db *DatabasePatch) Available() bool {
	return true
}

func (db *DatabasePatch) Lookup(ctx context.Context, ip netip.Addr, result any) error {
	res := db.db.Lookup(ip.Unmap())
	if err := res.Err(); err != nil {
		return err
	}
	if !res.Found() {
		return utils.ErrNotFound
	}
	return res.Decode(result)
}

func (db *DatabasePatch) Networks(ctx context.Context, options ...maxminddb.NetworksOption) (iter.Seq[maxminddb.Result], error) {
	return db.db.Networks(options...), nil
}

func (db *DatabasePatch) RawData(ctx context.Context) (io.Reader, error) {
	return bytes.NewReader(db.dbRaw), nil
}

func (db *DatabasePatch) MetaData(ctx context.Context) (*maxminddb.Metadata, error) {
	return &db.db.Metadata, nil
}
