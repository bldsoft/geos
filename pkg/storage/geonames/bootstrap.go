package geonames

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/bldsoft/geos/pkg/storage/source"
	"golang.org/x/sync/errgroup"
)

const fallbackGeonamesDir = "/etc/geos/geonames"

func (s *GeoNameStorage) missingDumps(ctx context.Context) ([]*source.TSUpdatableFile, error) {
	var missing []*source.TSUpdatableFile
	for _, file := range []*source.TSUpdatableFile{s.source.CountriesFile, s.source.AdminDivisionsFile, s.source.Cities500File} {
		exists, err := file.LocalFileRepository.Exists(ctx, file.LocalPath)
		if err != nil {
			return nil, fmt.Errorf("check GeoNames dump %q: %w", file.LocalPath, err)
		}
		if !exists {
			missing = append(missing, file)
		}
	}
	return missing, nil
}

func (s *GeoNameStorage) seedBundledDumps(ctx context.Context, dir string) error {
	missing, err := s.missingDumps(ctx)
	if err != nil {
		return err
	}
	var seedErr error
	for _, file := range missing {
		if err := s.copyBundledDump(ctx, dir, file.LocalPath); err != nil {
			seedErr = errors.Join(seedErr, fmt.Errorf("seed GeoNames dump %q: %w", file.LocalPath, err))
		}
	}
	return seedErr
}

func (s *GeoNameStorage) copyBundledDump(ctx context.Context, dir, destination string) error {
	path := filepath.Join(dir, filepath.Base(destination))
	bundled, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer bundled.Close()

	info, err := bundled.Stat()
	if err != nil {
		return err
	}
	return s.installMissingDump(ctx, destination, bundled, info.ModTime())
}

func (s *GeoNameStorage) downloadMissingDumps(ctx context.Context) error {
	missing, err := s.missingDumps(ctx)
	if err != nil {
		return err
	}

	var group errgroup.Group
	for _, file := range missing {
		group.Go(func() error {
			if err := s.downloadMissingDump(ctx, file); err != nil {
				return fmt.Errorf("download missing GeoNames dump %q: %w", file.LocalPath, err)
			}
			return nil
		})
	}
	return group.Wait()
}

func (s *GeoNameStorage) downloadMissingDump(ctx context.Context, file *source.TSUpdatableFile) error {
	if file.RemoteURL == "" {
		return source.ErrRemoteURLNotSet
	}
	reader, err := file.RemoteFileRepository.Reader(ctx, file.RemoteURL)
	if err != nil {
		return err
	}
	defer reader.Close()

	return s.installMissingDump(ctx, file.LocalPath, reader, time.Time{})
}

func (*GeoNameStorage) installMissingDump(ctx context.Context, path string, input io.Reader, modified time.Time) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())

	_, copyErr := io.Copy(temp, input)
	if err := errors.Join(copyErr, temp.Close()); err != nil {
		return err
	}
	if err := os.Chmod(temp.Name(), 0o644); err != nil {
		return err
	}
	if !modified.IsZero() {
		if err := os.Chtimes(temp.Name(), modified, modified); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Publish only if the destination is still absent. Another process may have fetched it.
	if err := os.Link(temp.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}
