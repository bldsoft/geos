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
	"github.com/bldsoft/gost/utils/errgroup"
	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/inserter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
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

func (*MultiMaxMindDB) openDatabaseReader(ctx context.Context, database Database) (*maxminddb.Reader, error) {
	reader, err := database.RawData(ctx)
	if err != nil {
		return nil, err
	}

	if buf, ok := reader.(*bytes.Buffer); ok {
		return maxminddb.OpenBytes(buf.Bytes())
	}

	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	return maxminddb.OpenBytes(data)
}

func (db *MultiMaxMindDB) totalNodes(ctx context.Context) int {
	totalNodes := 0
	for _, db := range db.databases() {
		if meta, _ := db.MetaData(ctx); meta != nil {
			totalNodes += int(meta.NodeCount)
		}
	}
	return totalNodes
}

func (db *MultiMaxMindDB) nonEmptyDatabases(ctx context.Context) []Database {
	var res []Database
	for _, database := range db.databases() {
		if !db.isEmptyDatabase(ctx, database) {
			res = append(res, database)
		}
	}
	return res
}

func (db *MultiMaxMindDB) isEmptyDatabase(ctx context.Context, database Database) bool {
	meta, err := database.MetaData(ctx)
	if err != nil {
		return true
	}
	return meta.NodeCount == 0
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

	databases := db.nonEmptyDatabases(ctx)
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

	data, err := db.merge(ctx)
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

func (db *MultiMaxMindDB) writerOptions(meta *maxminddb.Metadata) mmdbwriter.Options {
	desc := make(map[string]string, len(meta.Description))
	maps.Copy(desc, meta.Description)
	opts := mmdbwriter.Options{
		BuildEpoch:              int64(meta.BuildEpoch),
		DatabaseType:            meta.DatabaseType,
		Description:             desc,
		Languages:               append([]string(nil), meta.Languages...),
		IncludeReservedNetworks: true,
		DisableIPv4Aliasing:     true,
	}
	if meta.IPVersion != 0 {
		opts.IPVersion = int(meta.IPVersion)
	}
	if meta.RecordSize != 0 {
		opts.RecordSize = int(meta.RecordSize)
	}
	return opts
}

func (db *MultiMaxMindDB) merge(ctx context.Context) ([]byte, error) {
	db.mergeCount.Add(1)

	meta, err := db.MetaData(ctx)
	if err != nil {
		return nil, err
	}
	tree, err := mmdbwriter.New(db.writerOptions(meta))
	if err != nil {
		return nil, err
	}

	currentNode, totalNodes := 0, db.totalNodes(ctx)
	percent := (totalNodes / 100) + 1

	const bufSize = 1000
	records := make(chan MMDBRecord, bufSize)

	var eg errgroup.Group
	eg.Go(func() error {
		defer close(records)
		for _, database := range db.databases() {
			dbReader, err := db.openDatabaseReader(ctx, database)
			if err != nil {
				return err
			}

			decoder := mmdbtype.NewUnmarshaler()
			for network := range dbReader.Networks() {
				if err := network.Err(); err != nil {
					return err
				}

				decoder.Clear()
				if err := network.Decode(decoder); err != nil {
					return err
				}
				data, _ := decoder.Result().(mmdbtype.Map)
				records <- MMDBRecord{Network: network.Prefix(), Data: data}
			}
		}

		return nil
	})

	eg.Go(func() error {
		for record := range records {
			if err := tree.InsertFunc(prefixToNetIPNet(record.Network), inserter.ReplaceWith(record.Data)); err != nil {
				log.FromContext(ctx).WarnWithFields(log.Fields{"err": err}, "failed to insert network")
				continue
			}
			currentNode++
			if currentNode%percent == 0 {
				percents := currentNode / percent
				log.FromContext(ctx).Debugf("Merging databases %d%%", percents)
			}
		}
		return nil
	})

	if err := eg.Wait(); err != nil {
		return nil, err
	}
	log.FromContext(ctx).Debug("Merging databases 100%")

	var buf bytes.Buffer
	if _, err := tree.WriteTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (db *MultiMaxMindDB) Reader(ctx context.Context) (*maxminddb.Reader, error) {
	return db.openDatabaseReader(ctx, db)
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
