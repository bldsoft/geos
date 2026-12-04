package geonames

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/bldsoft/geos/pkg/entity"
	"github.com/bldsoft/geos/pkg/storage/source"
	"github.com/stretchr/testify/require"
)

func TestPatchedStorageAddConsultsCustom(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	patchPath := filepath.Join(dir, "geonames_patch.json")
	body := `[
		{
			"city": {"geoNameID": 1, "name": "Testville"},
			"subdivision": {"geoNameID": 2, "name": "Testsub"},
			"country": {"geoNameID": 3, "name": "TC"},
			"continent": {"geoNameID": 4, "name": "EU"}
		}
	]`
	require.NoError(t, os.WriteFile(patchPath, []byte(body), 0o644))

	custom := NewCustomStorage(context.Background(), source.NewTSUpdatableFile(patchPath, ""))
	patched := &PatchedStorage{MultiStorage: *NewMultiStorage()}
	patched.Add(custom)

	cities, err := patched.Cities(context.Background(), entity.GeoNameFilter{})
	require.NoError(t, err)
	require.Len(t, cities, 1)
	require.Equal(t, "Testville", cities[0].Name)
}

func TestStoragePatchHonorsLimit(t *testing.T) {
	t.Parallel()

	var records []CustomGeonamesRecord
	for i := 1; i <= 5; i++ {
		records = append(records, NewCustomGeonamesRecord("Place", i))
	}
	patch := NewStoragePatch(records)
	ctx := context.Background()

	cities, err := patch.Cities(ctx, entity.GeoNameFilter{Limit: 2})
	require.NoError(t, err)
	require.Len(t, cities, 2)

	subdivisions, err := patch.Subdivisions(ctx, entity.GeoNameFilter{Limit: 3})
	require.NoError(t, err)
	require.Len(t, subdivisions, 3)

	countries, err := patch.Countries(ctx, entity.GeoNameFilter{Limit: 1})
	require.NoError(t, err)
	require.Len(t, countries, 1)

	cities, err = patch.Cities(ctx, entity.GeoNameFilter{})
	require.NoError(t, err)
	require.Len(t, cities, 5)
}

type countingStorage struct {
	Storage
	cityCalls        int
	subdivisionCalls int
	countryCalls     int
}

func (s *countingStorage) Cities(ctx context.Context, filter entity.GeoNameFilter) ([]*entity.GeoName, error) {
	s.cityCalls++
	return s.Storage.Cities(ctx, filter)
}

func (s *countingStorage) Subdivisions(ctx context.Context, filter entity.GeoNameFilter) ([]*entity.GeoNameAdminSubdivision, error) {
	s.subdivisionCalls++
	return s.Storage.Subdivisions(ctx, filter)
}

func (s *countingStorage) Countries(ctx context.Context, filter entity.GeoNameFilter) ([]*entity.GeoNameCountry, error) {
	s.countryCalls++
	return s.Storage.Countries(ctx, filter)
}

func TestMultiStorageStopsWhenLimitIsFilled(t *testing.T) {
	t.Parallel()

	newPatch := func(count int) Storage {
		var records []CustomGeonamesRecord
		for i := 1; i <= count; i++ {
			records = append(records, NewCustomGeonamesRecord("Place", i))
		}

		return NewStoragePatch(records)
	}
	first, second := newPatch(3), newPatch(5)
	ctx := context.Background()

	tests := []struct {
		limit           uint32
		want            int
		wantSecondCalls int
	}{
		{limit: 0, want: 8, wantSecondCalls: 1},
		{limit: 2, want: 2, wantSecondCalls: 0},
		{limit: 3, want: 3, wantSecondCalls: 0},
		{limit: 4, want: 4, wantSecondCalls: 1},
		{limit: 8, want: 8, wantSecondCalls: 1},
		{limit: 20, want: 8, wantSecondCalls: 1},
	}
	for _, tt := range tests {
		later := &countingStorage{Storage: second}
		multi := NewMultiStorage(first, later)
		filter := entity.GeoNameFilter{Limit: tt.limit}

		cities, err := multi.Cities(ctx, filter)
		require.NoError(t, err)
		require.Len(t, cities, tt.want, "cities, limit %d", tt.limit)
		require.Equal(t, tt.wantSecondCalls, later.cityCalls, "second city source, limit %d", tt.limit)

		subdivisions, err := multi.Subdivisions(ctx, filter)
		require.NoError(t, err)
		require.Len(t, subdivisions, tt.want, "subdivisions, limit %d", tt.limit)
		require.Equal(t, tt.wantSecondCalls, later.subdivisionCalls, "second subdivision source, limit %d", tt.limit)

		countries, err := multi.Countries(ctx, filter)
		require.NoError(t, err)
		require.Len(t, countries, tt.want, "countries, limit %d", tt.limit)
		require.Equal(t, tt.wantSecondCalls, later.countryCalls, "second country source, limit %d", tt.limit)
	}
}

func TestStoragePatchMatchesIndexedSearchCaseRules(t *testing.T) {
	t.Parallel()

	record := NewCustomGeonamesRecord("Minsk", 1)
	record.Country.Name = "BY"
	patch := NewStoragePatch([]CustomGeonamesRecord{record})
	var indexed index[*entity.GeoName]
	indexed.Init(patch.cities)

	tests := []struct {
		name   string
		filter entity.GeoNameFilter
	}{
		{name: "name prefix", filter: entity.GeoNameFilter{NamePrefix: "mIN"}},
		{name: "country code", filter: entity.GeoNameFilter{CountryCodes: []string{"by"}}},
		{name: "prefix and country", filter: entity.GeoNameFilter{NamePrefix: "min", CountryCodes: []string{"by"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := indexed.GetFiltered(tt.filter)
			require.Len(t, want, 1)
			got, err := patch.Cities(t.Context(), tt.filter)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}
