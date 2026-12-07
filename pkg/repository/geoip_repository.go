package repository

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"path/filepath"
	"time"

	"github.com/bldsoft/geos/pkg/entity"
	"github.com/bldsoft/geos/pkg/storage/asn"
	"github.com/bldsoft/geos/pkg/storage/maxmind"
	"github.com/bldsoft/geos/pkg/storage/source"
	"github.com/bldsoft/geos/pkg/utils"
	"github.com/bldsoft/gost/log"
	"github.com/bldsoft/gost/utils/errgroup"
	"golang.org/x/sync/singleflight"
)

var (
	ErrGeoIPCSVNotReady = fmt.Errorf("geoip csv dump is %w", utils.ErrNotReady)
	ErrGeoIPCSVDisabled = fmt.Errorf("geoip csv dump is %w", utils.ErrDisabled)

	ErrCSVNotSupported = fmt.Errorf("%w: csv format", errors.ErrUnsupported)
	ErrDBNotAvailable  = fmt.Errorf("db %w", utils.ErrNotAvailable)
)

type DumpFormat string

const (
	DumpFormatCSV        DumpFormat = "csv"
	DumpFormatGzippedCSV DumpFormat = "csv.gz"
	DumpFormatMMDB       DumpFormat = "mmdb"
)

type MaxmindDBType string

const (
	MaxmindDBTypeCity    MaxmindDBType = "city"
	MaxmindDBTypeISP     MaxmindDBType = "isp"
	MaxmindDBTypeHosting MaxmindDBType = "hosting"
)

func openPatchedDB[T interface {
	maxmind.CSVEntity
	maxmind.PatchEntity
}](
	conf DBConfig, customPrefix, csvDumpDir string, required bool, initialLoadsDone <-chan struct{},
) *maxmindDBWithCachedCSVDump {
	logger := log.Logger.WithFields(log.Fields{"db": customPrefix})
	ctx := context.WithValue(context.Background(), log.LoggerCtxKey, logger)

	if len(conf.LocalPath) == 0 && len(conf.RemoteURL) == 0 && !required {
		logger.Info("DB is not set, skipping")
		return nil
	}

	dbSource := source.NewMMDBSource(conf.LocalPath, conf.RemoteURL)
	originalDB, err := maxmind.Open(ctx, dbSource)
	if err != nil {
		if required {
			logger.Fatalf("Failed to read db: %s", err)
		}
		logger.Warnf("Failed to read db: %s", err)
		return nil
	}

	patchedDB := maxmind.NewPatchedDatabase(originalDB)

	if conf.PatchesLocation != "" {
		patchesSource, err := source.OpenPatchFile(conf.PatchesLocation, filepath.Dir(conf.LocalPath), customPrefix)
		switch {
		case err == nil:
			customDB := maxmind.NewCustomDatabase(ctx, patchesSource, maxmind.JSONPatchDecoder[T]{})
			patchedDB = patchedDB.SetCustom(customDB)
		case required:
			logger.Fatalf("Failed to open patch source: %s", err)
		default:
			logger.Warnf("Failed to open patch source, continuing with the unpatched db: %s", err)
		}
	}

	return withCachedCSVDump[T](ctx, patchedDB, filepath.Join(csvDumpDir, customPrefix+".csv"), initialLoadsDone)
}

type DBConfig struct {
	LocalPath       string
	RemoteURL       string
	PatchesLocation string
}

type GeoIPRepositoryConfig struct {
	City                           DBConfig
	ISP                            DBConfig
	Hosting                        DBConfig
	CSVDirPath                     string
	AutoUpdatePeriod               time.Duration
	InitialGeoNamesLoadAttemptDone <-chan struct{}
}

type GeoIPRepository struct {
	cfg                      GeoIPRepositoryConfig
	dbCity, dbISP, dbHosting *maxmindDBWithCachedCSVDump

	checkUpdatesSF singleflight.Group

	cityUpdater, ispUpdater, hostingUpdater *baseUpdateRepository

	asns *asn.ASNStorage
}

func NewGeoIPRepository(cfg GeoIPRepositoryConfig) *GeoIPRepository {
	initialLoadsDone := make(chan struct{})
	res := &GeoIPRepository{
		cfg:       cfg,
		dbCity:    openPatchedDB[entity.City](cfg.City, string(MaxmindDBTypeCity), cfg.CSVDirPath, true, initialLoadsDone),
		dbISP:     openPatchedDB[entity.ISP](cfg.ISP, string(MaxmindDBTypeISP), cfg.CSVDirPath, false, initialLoadsDone),
		dbHosting: openPatchedDB[entity.Hosting](cfg.Hosting, string(MaxmindDBTypeHosting), cfg.CSVDirPath, false, initialLoadsDone),
	}
	res.cityUpdater = NewBaseUpdateRepository(
		"geoip_city.lock",
		cfg.AutoUpdatePeriod,
		res.dbCity.Update,
	)

	res.ispUpdater = NewBaseUpdateRepository(
		"geoip_isp.lock",
		cfg.AutoUpdatePeriod,
		func(ctx context.Context, force bool) error {
			if res.dbISP == nil {
				return utils.ErrDisabled
			}
			if err := res.dbISP.Update(ctx, force); err != nil {
				return err
			}
			res.asns.Update(ctx)
			return nil
		},
	)
	res.hostingUpdater = NewBaseUpdateRepository(
		"geoip_hosting.lock",
		cfg.AutoUpdatePeriod,
		func(ctx context.Context, force bool) error {
			if res.dbHosting == nil {
				return utils.ErrDisabled
			}
			return res.dbHosting.Update(ctx, force)
		},
	)
	res.cityUpdater.startAfter = initialLoadsDone
	res.ispUpdater.startAfter = initialLoadsDone
	res.hostingUpdater.startAfter = initialLoadsDone

	if res.dbISP != nil {
		res.asns = asn.NewASNStorage(context.Background(), res.dbISP.PatchedDatabase)
	}
	go func() {
		if cfg.InitialGeoNamesLoadAttemptDone != nil {
			<-cfg.InitialGeoNamesLoadAttemptDone
		}
		if res.asns != nil {
			<-res.asns.InitialLoadAttemptDone()
		}
		close(initialLoadsDone)
	}()
	return res
}

func (r *GeoIPRepository) ASNs(ctx context.Context, filter entity.ASNFilter) ([]*entity.ASN, error) {
	if r.asns == nil {
		return nil, ErrGeoIPCSVDisabled
	}
	return r.asns.GetFiltered(ctx, filter)
}

func lookup[T any](ctx context.Context, db maxmind.Database, ip netip.Addr) (*T, error) {
	var obj T
	return &obj, db.Lookup(ctx, ip, &obj)
}

func (r *GeoIPRepository) Country(ctx context.Context, ip netip.Addr) (*entity.Country, error) {
	return lookup[entity.Country](ctx, r.dbCity, ip)
}

func (r *GeoIPRepository) City(ctx context.Context, ip netip.Addr, includeISP bool) (*entity.City, error) {
	city, err := lookup[entity.City](ctx, r.dbCity, ip)
	if err != nil {
		return nil, err
	}
	if includeISP && r.dbISP != nil {
		var isp entity.ISP
		err := r.dbISP.Lookup(ctx, ip, &isp)
		if err != nil {
			log.FromContext(ctx).ErrorWithFields(log.Fields{"err": err}, "Failed to fill ISP")
		} else {
			city.ISP = &isp
		}
	}
	return city, nil
}

func (r *GeoIPRepository) CityLite(ctx context.Context, ip netip.Addr, lang string) (*entity.CityLite, error) {
	cityLiteDB, err := lookup[entity.CityLiteDb](ctx, r.dbCity, ip)
	if err != nil {
		return nil, err
	}
	return entity.DbToCityLite(cityLiteDB, lang), nil
}

func (r *GeoIPRepository) Hosting(ctx context.Context, ip netip.Addr) (*entity.Hosting, error) {
	if r.dbHosting == nil {
		return nil, ErrGeoIPCSVDisabled
	}
	return lookup[entity.Hosting](ctx, r.dbHosting, ip)
}

func (r *GeoIPRepository) MetaData(ctx context.Context, dbType MaxmindDBType) (*entity.MetaData, error) {
	db, err := r.database(ctx, dbType)
	if err != nil {
		return nil, err
	}
	return db.MetaData(ctx)
}

func (r *GeoIPRepository) Database(ctx context.Context, dbType MaxmindDBType, format DumpFormat) (*entity.Database, error) {
	db, err := r.database(ctx, dbType)
	if err != nil {
		return nil, err
	}
	meta, err := db.MetaData(ctx)
	if err != nil {
		return nil, err
	}
	var data io.Reader
	ext := string(format)
	switch format {
	case DumpFormatCSV:
		fallthrough
	case DumpFormatGzippedCSV:
		if csvDumper, ok := db.(maxmind.CSVDumper); ok {
			data, err = csvDumper.CSV(ctx, format == DumpFormatGzippedCSV)
			ext = string(DumpFormatCSV)
		} else {
			return nil, fmt.Errorf("%s: %w", dbType, ErrCSVNotSupported)
		}
	case DumpFormatMMDB:
		data, err = db.RawData(ctx)
	default:
		return nil, utils.ErrUnknownFormat
	}
	if err != nil {
		return nil, err
	}
	return &entity.Database{
		Data:     data,
		MetaData: *meta,
		Ext:      "." + ext,
	}, nil
}

func (r *GeoIPRepository) database(_ context.Context, dbType MaxmindDBType) (maxmind.Database, error) {
	var db maxmind.Database
	switch dbType {
	case MaxmindDBTypeCity:
		db = r.dbCity
	case MaxmindDBTypeISP:
		if r.dbISP == nil {
			return nil, ErrGeoIPCSVDisabled
		}
		db = r.dbISP
	case MaxmindDBTypeHosting:
		if r.dbHosting == nil {
			return nil, ErrGeoIPCSVDisabled
		}
		db = r.dbHosting
	default:
		return nil, errors.New("unknown database type")
	}

	if db == nil {
		return nil, ErrDBNotAvailable
	}
	return db, nil
}

func (r *GeoIPRepository) Run(ctx context.Context) error {
	var errGroup errgroup.Group
	errGroup.Go(func() error {
		return r.cityUpdater.Run(ctx)
	})
	errGroup.Go(func() error {
		return r.ispUpdater.Run(ctx)
	})
	errGroup.Go(func() error {
		return r.hostingUpdater.Run(ctx)
	})
	return errGroup.Wait()
}

func (r *GeoIPRepository) StartUpdate(ctx context.Context, dbType MaxmindDBType) error {
	switch dbType {
	case MaxmindDBTypeCity:
		return r.cityUpdater.StartUpdate(ctx)
	case MaxmindDBTypeISP:
		return r.ispUpdater.StartUpdate(ctx)
	case MaxmindDBTypeHosting:
		return r.hostingUpdater.StartUpdate(ctx)
	default:
		return errors.New("unknown database type")
	}
}

func (r *GeoIPRepository) CheckUpdates(ctx context.Context, dbType MaxmindDBType) (entity.DBUpdate[entity.PatchedMMDBVersion], error) {
	result, err, _ := r.checkUpdatesSF.Do("check_updates_"+string(dbType), func() (any, error) {
		switch dbType {
		case MaxmindDBTypeCity:
			return r.checkCityUpdates(ctx)
		case MaxmindDBTypeISP:
			return r.checkISPUpdates(ctx)
		case MaxmindDBTypeHosting:
			return r.checkHostingUpdates(ctx)
		default:
			return entity.DBUpdate[entity.PatchedMMDBVersion]{}, errors.New("unknown database type")
		}
	})
	return result.(entity.DBUpdate[entity.PatchedMMDBVersion]), err
}

func (r *GeoIPRepository) CurrentVersion(ctx context.Context, dbType MaxmindDBType) (entity.PatchedMMDBVersion, error) {
	db, err := r.database(ctx, dbType)
	if err != nil {
		return entity.PatchedMMDBVersion{}, err
	}
	return db.(*maxmindDBWithCachedCSVDump).currentVersion(ctx)
}

func (r *GeoIPRepository) checkCityUpdates(ctx context.Context) (entity.DBUpdate[entity.PatchedMMDBVersion], error) {
	update, err := r.dbCity.CheckUpdates(ctx)
	if err != nil {
		return entity.DBUpdate[entity.PatchedMMDBVersion]{}, err
	}
	return entity.NewDBUpdate(
		update,
		r.cityUpdater.IsInProgress(),
		r.cityUpdater.LastErr(),
	), nil
}

func (r *GeoIPRepository) checkISPUpdates(ctx context.Context) (entity.DBUpdate[entity.PatchedMMDBVersion], error) {
	if r.dbISP == nil {
		return entity.DBUpdate[entity.PatchedMMDBVersion]{}, ErrGeoIPCSVDisabled
	}
	update, err := r.dbISP.CheckUpdates(ctx)
	if err != nil {
		return entity.DBUpdate[entity.PatchedMMDBVersion]{}, err
	}
	return entity.NewDBUpdate(
		update,
		r.ispUpdater.IsInProgress(),
		r.ispUpdater.LastErr(),
	), nil
}

func (r *GeoIPRepository) checkHostingUpdates(ctx context.Context) (entity.DBUpdate[entity.PatchedMMDBVersion], error) {
	if r.dbHosting == nil {
		return entity.DBUpdate[entity.PatchedMMDBVersion]{}, ErrGeoIPCSVDisabled
	}
	update, err := r.dbHosting.CheckUpdates(ctx)
	if err != nil {
		return entity.DBUpdate[entity.PatchedMMDBVersion]{}, err
	}
	return entity.NewDBUpdate(
		update,
		r.hostingUpdater.IsInProgress(),
		r.hostingUpdater.LastErr(),
	), nil
}
