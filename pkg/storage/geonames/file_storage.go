package geonames

import (
	"context"
	"fmt"
	"io"

	"github.com/bldsoft/geos/pkg/entity"
	"github.com/bldsoft/geos/pkg/storage/source"
	"github.com/bldsoft/geos/pkg/utils"
	"github.com/mkrou/geonames"
)

const fallbackGeonamesDir = "/etc/geos/geonames" // hardcoded in docker image

var (
	ErrGeoNameNotReady = fmt.Errorf("geoname csv dump is %w", utils.ErrNotReady)
	ErrGeoNameDisabled = fmt.Errorf("geoname csv dump is %w", utils.ErrDisabled)
)

type geonameIndex[T entity.GeoNameEntity] interface {
	Init(collection []T)
	GetFiltered(filter entity.GeoNameFilter) []T
}
type geonameEntityStorage[T entity.GeoNameEntity] struct {
	collection []T
	index      geonameIndex[T]
}

func newGeonameEntityStorage[T entity.GeoNameEntity](ctx context.Context, file *source.TSUpdatableFile, fill func(geonames.Parser) ([]T, error)) (*geonameEntityStorage[T], error) {
	parser := geonames.Parser(func(filename string) (io.ReadCloser, error) {
		return file.Reader(ctx)
	})
	collection, err := fill(parser)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", file.LocalPath, err)
	}

	idx := &index[T]{}
	idx.Init(collection)
	return &geonameEntityStorage[T]{collection: collection, index: idx}, nil
}

func (s *geonameEntityStorage[T]) GetEntities(ctx context.Context, filter entity.GeoNameFilter) ([]T, error) {
	if len(s.collection) == 0 {
		return nil, ErrGeoNameDisabled
	}
	filtered := s.index.GetFiltered(filter)
	if filter.Limit != 0 && len(filtered) > int(filter.Limit) {
		return filtered[:filter.Limit], nil
	}
	return filtered, nil
}
