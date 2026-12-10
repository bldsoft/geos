package geonames

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/bldsoft/geos/pkg/entity"
	"github.com/bldsoft/geos/pkg/storage/source"
	"github.com/bldsoft/geos/pkg/utils"
	"github.com/bldsoft/gost/log"
	"github.com/mkrou/geonames"
	"github.com/mkrou/geonames/models"
	"golang.org/x/sync/errgroup"
)

type Continent int

const (
	AF = 6255146
	AS = 6255147
	EU = 6255148
	NA = 6255149
	OC = 6255151
	SA = 6255150
	AN = 6255152
)

func GeoNameContinents() []*entity.GeoNameContinent {
	return []*entity.GeoNameContinent{
		entity.NewGeoNameContinent(AF, "AF", "Africa"),
		entity.NewGeoNameContinent(AS, "AS", "Asia"),
		entity.NewGeoNameContinent(EU, "EU", "Europe"),
		entity.NewGeoNameContinent(NA, "NA", "North America"),
		entity.NewGeoNameContinent(OC, "OC", "Oceania"),
		entity.NewGeoNameContinent(SA, "SA", "South America"),
		entity.NewGeoNameContinent(AN, "AN", "Antarctica"),
	}
}

const initialLoadRetryInterval = time.Minute
const loadAttemptTimeout = time.Minute

type geoNameSnapshot struct {
	version      source.ModTimeVersion
	countries    *geonameEntityStorage[*entity.GeoNameCountry]
	subdivisions *geonameEntityStorage[*entity.GeoNameAdminSubdivision]
	cities       *geonameEntityStorage[*entity.GeoName]
}

type GeoNameStorage struct {
	source                 *source.GeoNamesSource
	initialLoadAttemptDone chan struct{}
	snapshot               atomic.Pointer[geoNameSnapshot]
	reloadPending          atomic.Bool
}

func NewStorage(ctx context.Context, source *source.GeoNamesSource, syncInit ...bool) *GeoNameStorage {
	return newStorage(ctx, source, fallbackGeonamesDir, len(syncInit) > 0 && syncInit[0])
}

func newStorage(ctx context.Context, source *source.GeoNamesSource, bundledDir string, syncInit bool) *GeoNameStorage {
	s := &GeoNameStorage{
		source:                 source,
		initialLoadAttemptDone: make(chan struct{}),
	}

	if syncInit {
		s.initialize(ctx, bundledDir)
	} else {
		go s.initialize(ctx, bundledDir)
	}

	return s
}

func (s *GeoNameStorage) InitialLoadAttemptDone() <-chan struct{} {
	return s.initialLoadAttemptDone
}

func (s *GeoNameStorage) initialize(ctx context.Context, bundledDir string) {
	if err := s.seedBundledDumps(ctx, bundledDir); err != nil {
		log.FromContext(ctx).WarnWithFields(log.Fields{"err": err}, "Failed to seed bundled GeoNames dumps")
	}

	missing, err := s.missingDumps(ctx)
	if err == nil && len(missing) == 0 {
		err = s.loadInitial(ctx)
	}
	close(s.initialLoadAttemptDone)

	if err == nil && len(missing) > 0 {
		err = s.downloadAndLoadInitial(ctx)
	}
	for err != nil && ctx.Err() == nil {
		log.FromContext(ctx).ErrorWithFields(log.Fields{"err": err}, "Failed to load GeoNames dump")
		backoff := time.NewTimer(initialLoadRetryInterval)
		select {
		case <-ctx.Done():
			backoff.Stop()
			return
		case <-backoff.C:
			err = s.downloadAndLoadInitial(ctx)
		}
	}
}

func (s *GeoNameStorage) downloadAndLoadInitial(ctx context.Context) error {
	if err := s.downloadMissingDumps(ctx); err != nil {
		return err
	}
	return s.loadInitial(ctx)
}

func (s *GeoNameStorage) loadInitial(ctx context.Context) error {
	return utils.RunDatabaseUpdate(ctx, func() error {
		if s.snapshot.Load() != nil {
			return nil
		}
		return s.fill(ctx)
	})
}

func (s *GeoNameStorage) fill(ctx context.Context) error {
	loadCtx, cancel := context.WithTimeout(ctx, loadAttemptTimeout)
	defer cancel()
	group, ctx := errgroup.WithContext(loadCtx)
	snapshot := &geoNameSnapshot{}

	group.Go(func() error {
		var err error
		snapshot.countries, err = newGeonameEntityStorage(ctx, s.source.CountriesFile, func(parser geonames.Parser) ([]*entity.GeoNameCountry, error) {
			var countries []*entity.GeoNameCountry
			err := parser.GetCountries(func(c *models.Country) error {
				countries = append(countries, &entity.GeoNameCountry{Country: c})
				return nil
			})
			return countries, err
		})
		return err
	})

	group.Go(func() error {
		var err error
		snapshot.subdivisions, err = newGeonameEntityStorage(ctx, s.source.AdminDivisionsFile, func(parser geonames.Parser) ([]*entity.GeoNameAdminSubdivision, error) {
			var subdivisions []*entity.GeoNameAdminSubdivision
			err := parser.GetAdminDivisions(func(division *models.AdminDivision) error {
				subdivisions = append(subdivisions, &entity.GeoNameAdminSubdivision{AdminDivision: division})
				return nil
			})
			return subdivisions, err
		})
		return err
	})

	group.Go(func() error {
		var err error
		snapshot.cities, err = newGeonameEntityStorage(ctx, s.source.Cities500File, func(parser geonames.Parser) ([]*entity.GeoName, error) {
			var cities []*entity.GeoName
			err := parser.GetGeonames(geonames.Cities500, func(c *models.Geoname) error {
				cities = append(cities, &entity.GeoName{Geoname: c})
				return nil
			})
			return cities, err
		})
		return err
	})

	if err := group.Wait(); err != nil {
		return err
	}
	s.fillAdditionalFields(snapshot.countries, snapshot.subdivisions, snapshot.cities)

	if err := loadCtx.Err(); err != nil {
		return err
	}

	version, err := s.source.CurrentVersion(loadCtx)
	if err != nil {
		return err
	}
	snapshot.version = version
	s.snapshot.Store(snapshot)
	s.reloadPending.Store(false)
	return nil
}

func (r *GeoNameStorage) fillAdditionalFields(
	countries *geonameEntityStorage[*entity.GeoNameCountry],
	subdivisions *geonameEntityStorage[*entity.GeoNameAdminSubdivision],
	cities *geonameEntityStorage[*entity.GeoName],
) {
	countryCodeToContinent := make(map[string]*entity.GeoNameContinent)
	countryCodeToCountry := make(map[string]*entity.GeoNameCountry)
	subdivisionCodeToSubdivision := make(map[string]*entity.GeoNameAdminSubdivision)

	for _, country := range countries.collection {
		var continent *entity.GeoNameContinent
		for _, c := range r.Continents(context.Background()) {
			if c.Code() == country.Continent {
				continent = c
				break
			}
		}
		if continent == nil {
			continue
		}

		country.ContinentName = continent.GetContinentName()

		countryCodeToCountry[country.GetCountryCode()] = country
		countryCodeToContinent[country.GetCountryCode()] = continent
	}

	for _, subdiv := range subdivisions.collection {
		if country, ok := countryCodeToCountry[subdiv.GetCountryCode()]; ok {
			subdiv.CountryName = country.GetName()
		}

		if continent, ok := countryCodeToContinent[subdiv.GetCountryCode()]; ok {
			subdiv.ContinentCode = continent.GetContinentCode()
			subdiv.ContinentName = continent.GetName()
		}

		subdivisionCodeToSubdivision[subdiv.Code] = subdiv
	}

	for _, city := range cities.collection {
		if country, ok := countryCodeToCountry[city.GetCountryCode()]; ok {
			city.CountryCode = country.GetCountryCode()
			city.CountryName = country.GetCountryName()
		}
		if continent, ok := countryCodeToContinent[city.GetCountryCode()]; ok {
			city.ContinentCode = continent.GetContinentCode()
			city.ContinentName = continent.GetName()
		}
		if subdiv, ok := subdivisionCodeToSubdivision[city.CountryCode+"."+city.Admin1Code]; ok {
			city.SubdivisionName = subdiv.GetSubdivisionName()
		}
	}
}

func (r *GeoNameStorage) Continents(ctx context.Context) []*entity.GeoNameContinent {
	return GeoNameContinents()
}

func (s *GeoNameStorage) Countries(ctx context.Context, filter entity.GeoNameFilter) ([]*entity.GeoNameCountry, error) {
	snapshot := s.snapshot.Load()
	if snapshot == nil {
		return nil, ErrGeoNameNotReady
	}
	return snapshot.countries.GetEntities(ctx, filter)
}

func (s *GeoNameStorage) Subdivisions(ctx context.Context, filter entity.GeoNameFilter) ([]*entity.GeoNameAdminSubdivision, error) {
	snapshot := s.snapshot.Load()
	if snapshot == nil {
		return nil, ErrGeoNameNotReady
	}
	return snapshot.subdivisions.GetEntities(ctx, filter)
}

func (s *GeoNameStorage) Cities(ctx context.Context, filter entity.GeoNameFilter) ([]*entity.GeoName, error) {
	snapshot := s.snapshot.Load()
	if snapshot == nil {
		return nil, ErrGeoNameNotReady
	}
	return snapshot.cities.GetEntities(ctx, filter)
}

func (s *GeoNameStorage) CheckUpdates(ctx context.Context) (entity.Update[source.ModTimeVersion], error) {
	update, err := s.source.CheckUpdates(ctx)
	if err != nil {
		return update, err
	}
	update.CurrentVersion = source.ModTimeVersion{}
	if snapshot := s.snapshot.Load(); snapshot != nil {
		update.CurrentVersion = snapshot.version
	}
	return update, nil
}

func (s *GeoNameStorage) CurrentVersion(_ context.Context) (source.ModTimeVersion, error) {
	snapshot := s.snapshot.Load()
	if snapshot == nil {
		return source.ModTimeVersion{}, ErrGeoNameNotReady
	}
	return snapshot.version, nil
}

func (s *GeoNameStorage) Update(ctx context.Context, force bool) error {
	if s.snapshot.Load() == nil {
		missing, err := s.missingDumps(ctx)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return ErrGeoNameNotReady
		}
	}

	update, err := s.source.CheckUpdates(ctx)
	if err != nil {
		return err
	}
	if update.RemoteVersion.Compare(update.CurrentVersion) > 0 {
		s.reloadPending.Store(true)
		if err := s.source.Update(ctx, force); err != nil {
			return err
		}
	}
	if s.snapshot.Load() == nil || s.reloadPending.Load() {
		return s.fill(ctx)
	}
	return nil
}
