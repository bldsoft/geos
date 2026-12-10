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
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/bldsoft/geos/pkg/utils"
	"github.com/bldsoft/gost/log"
	"github.com/oschwald/maxminddb-golang/v2"
)

var ErrNoDatabases = errors.New("no databases")

type mergedMMDB struct {
	key  string
	data []byte
}

type MultiMaxMindDB struct {
	dbs        []Database
	dbsMu      sync.RWMutex
	mergeMu    sync.Mutex
	merged     *mergedMMDB
	mergeCount atomic.Uint32
}

func NewMultiMaxMindDB(dbs ...Database) *MultiMaxMindDB {
	res := &MultiMaxMindDB{dbs: slices.Clone(dbs)}
	return res
}

func (db *MultiMaxMindDB) Add(dbs ...Database) *MultiMaxMindDB {
	db.mergeMu.Lock()
	defer db.mergeMu.Unlock()
	db.dbsMu.Lock()
	db.dbs = append(db.dbs, dbs...)
	db.dbsMu.Unlock()
	db.merged = nil
	return db
}

func (db *MultiMaxMindDB) databases() []Database {
	db.dbsMu.RLock()
	defer db.dbsMu.RUnlock()
	return db.dbs
}

func (db *MultiMaxMindDB) Lookup(ctx context.Context, ip netip.Addr, result any) error {
	ip = ip.Unmap()
	var multiErr error
	for _, v := range slices.Backward(db.databases()) {
		err := v.Lookup(ctx, ip, result)
		if err == nil {
			return nil
		}
		if !errors.Is(err, utils.ErrNotFound) {
			multiErr = errors.Join(multiErr, err)
		}
	}
	if multiErr != nil {
		return multiErr
	}
	return utils.ErrNotFound
}

func (*MultiMaxMindDB) databaseBytes(ctx context.Context, database Database) ([]byte, error) {
	reader, err := database.RawData(ctx)
	if err != nil {
		return nil, err
	}

	if buf, ok := reader.(*bytes.Buffer); ok {
		return buf.Bytes(), nil
	}

	return io.ReadAll(reader)
}

func (db *MultiMaxMindDB) appendLeafDatabases(ctx context.Context, leaves []Database) []Database {
	for _, database := range db.databases() {
		switch database := database.(type) {
		case *CustomDatabase:
			leaves = database.db().appendLeafDatabases(ctx, leaves)
		case *MultiMaxMindDB:
			leaves = database.appendLeafDatabases(ctx, leaves)
		default:
			if meta, err := database.MetaData(ctx); err == nil && meta != nil && meta.NodeCount != 0 {
				leaves = append(leaves, database)
			}
		}
	}

	return leaves
}

func (db *MultiMaxMindDB) mergedCacheKey(ctx context.Context, dbs []Database) (string, bool) {
	var b strings.Builder
	for _, database := range dbs {
		meta, err := database.MetaData(ctx)
		if err != nil || meta == nil {
			return "", false
		}
		fmt.Fprintf(&b, "%s|%d|%d\n", meta.DatabaseType, meta.BuildEpoch, meta.NodeCount)
	}
	return b.String(), true
}

func (db *MultiMaxMindDB) RawData(ctx context.Context) (io.Reader, error) {
	db.mergeMu.Lock()
	defer db.mergeMu.Unlock()

	databases := db.appendLeafDatabases(ctx, nil)
	switch len(databases) {
	case 0:
		return nil, ErrNoDatabases
	case 1:
		return databases[0].RawData(ctx)
	}

	key, ok := db.mergedCacheKey(ctx, databases)
	if ok && db.merged != nil && db.merged.key == key {
		return bytes.NewBuffer(db.merged.data), nil
	}

	meta, err := db.MetaData(ctx)
	if err != nil {
		return nil, err
	}

	db.mergeCount.Add(1)
	data, err := db.mergeMMDB(ctx, databases, *meta)
	if err != nil {
		return nil, err
	}
	if ok {
		db.merged = &mergedMMDB{key: key, data: data}
	}

	return bytes.NewBuffer(data), nil
}

func (db *MultiMaxMindDB) mergedBuildEpoch(base uint, patches ...uint) uint {
	epoch := base
	hasOlder := false
	for _, patch := range patches {
		if patch > epoch {
			epoch = patch
		} else if patch < base {
			hasOlder = true
		}
	}
	if hasOlder && epoch == base {
		epoch++
	}
	return epoch
}

func (db *MultiMaxMindDB) Reader(ctx context.Context) (*maxminddb.Reader, error) {
	data, err := db.databaseBytes(ctx, db)
	if err != nil {
		return nil, err
	}
	return maxminddb.OpenBytes(data)
}

func (db *MultiMaxMindDB) Networks(ctx context.Context, options ...maxminddb.NetworksOption) (iter.Seq[maxminddb.Result], error) {
	reader, err := db.Reader(ctx)
	if err != nil {
		return nil, err
	}
	return reader.Networks(options...), nil
}

func (db *MultiMaxMindDB) MetaData(ctx context.Context) (*maxminddb.Metadata, error) {
	databases := db.databases()
	if len(databases) == 0 {
		return nil, ErrNoDatabases
	}
	if len(databases) == 1 {
		return databases[0].MetaData(ctx)
	}

	mainMeta, err := databases[0].MetaData(ctx)
	if err != nil {
		return nil, err
	}

	res := *mainMeta
	res.Description = make(map[string]string)
	maps.Copy(res.Description, mainMeta.Description)
	res.Description["en"] += " patched by GEOS service."

	var patchEpochs []uint
	for _, child := range databases[1:] {
		meta, err := child.MetaData(ctx)
		if err != nil {
			log.FromContext(ctx).WarnWithFields(log.Fields{"err": err}, "failed to get db metadata")
			continue
		}
		patchEpochs = append(patchEpochs, meta.BuildEpoch)
	}
	res.BuildEpoch = db.mergedBuildEpoch(mainMeta.BuildEpoch, patchEpochs...)

	return &res, nil
}
