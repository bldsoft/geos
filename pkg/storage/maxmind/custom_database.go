package maxmind

import (
	"context"
	"fmt"
	"io"
	"iter"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/bldsoft/geos/pkg/entity"
	"github.com/bldsoft/geos/pkg/storage/source"
	"github.com/bldsoft/gost/log"
	"github.com/oschwald/maxminddb-golang/v2"
)

type CustomDatabase struct {
	base       atomic.Pointer[MultiMaxMindDB]
	source     *source.TSUpdatableFile
	decoder    PatchDecoder
	lastUpdate atomic.Pointer[source.ModTimeVersion]
}

func NewCustomDatabase(ctx context.Context, source *source.TSUpdatableFile, decoders ...PatchDecoder) *CustomDatabase {
	ctx = context.WithValue(ctx, log.LoggerCtxKey, log.FromContext(ctx).WithFields(log.Fields{"type": "patch"}))

	res := &CustomDatabase{
		source:  source,
		decoder: JSONPatchDecoder[entity.City]{},
	}
	if len(decoders) > 0 {
		res.decoder = decoders[0]
	}
	res.base.Store(NewMultiMaxMindDB())

	if err := res.update(ctx); err != nil {
		log.FromContext(ctx).Errorf("Failed to get patches: %v", err)
	}

	return res
}

func (db *CustomDatabase) db() *MultiMaxMindDB {
	return db.base.Load()
}

func (db *CustomDatabase) Lookup(ctx context.Context, ip netip.Addr, result any) error {
	return db.db().Lookup(ctx, ip, result)
}

func (db *CustomDatabase) Networks(ctx context.Context, options ...maxminddb.NetworksOption) (iter.Seq[maxminddb.Result], error) {
	return db.db().Networks(ctx, options...)
}

func (db *CustomDatabase) RawData(ctx context.Context) (io.Reader, error) {
	return db.db().RawData(ctx)
}

func (db *CustomDatabase) MetaData(ctx context.Context) (*maxminddb.Metadata, error) {
	meta, err := db.db().MetaData(ctx)
	if err != nil {
		return nil, fmt.Errorf("patch %q: %w", db.source.LocalPath, err)
	}
	return meta, nil
}

func (db *CustomDatabase) Update(ctx context.Context, force bool) error {
	update, err := db.source.CheckUpdates(ctx)
	if err != nil {
		return err
	}

	if db.source.RemoteURL == "" {
		if update.CurrentVersion.Compare(db.CurrentVersion()) > 0 {
			return db.update(ctx)
		}
		return nil
	}

	if update.RemoteVersion.Compare(update.CurrentVersion) > 0 {
		if err := db.source.Update(ctx, force); err != nil {
			return err
		}
	}

	if update.RemoteVersion.Compare(db.CurrentVersion()) > 0 {
		if err := db.update(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (db *CustomDatabase) update(ctx context.Context) error {
	var patches []Database
	var err error
	if strings.EqualFold(filepath.Ext(db.source.LocalPath), ".json") {
		patch, err := db.loadJSONPatch(ctx)
		if err != nil {
			return err
		}
		patches = []Database{patch}
	} else {
		patches, err = db.loadPatchArchive(ctx)
		if err != nil {
			return err
		}
	}

	version, err := db.source.Version(ctx)
	if err != nil {
		return err
	}

	db.base.Store(NewMultiMaxMindDB(patches...))
	v := version
	db.lastUpdate.Store(&v)
	return nil
}

func (db *CustomDatabase) CurrentVersion() source.ModTimeVersion {
	if v := db.lastUpdate.Load(); v != nil {
		return *v
	}
	return source.ModTimeVersion{}
}

func (db *CustomDatabase) CheckUpdates(ctx context.Context) (source.Update[source.ModTimeVersion], error) {
	update, err := db.source.CheckUpdates(ctx)
	if err != nil {
		return source.Update[source.ModTimeVersion]{}, err
	}
	if db.source.RemoteURL == "" {
		update.RemoteVersion = update.CurrentVersion
	}
	update.CurrentVersion = db.CurrentVersion()
	return update, nil
}
