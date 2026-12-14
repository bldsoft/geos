package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/bldsoft/geos/pkg/entity"
	"github.com/bldsoft/geos/pkg/storage/maxmind"
	"github.com/bldsoft/geos/pkg/storage/maxmind/mmdb"
	"github.com/bldsoft/geos/pkg/storage/source"
	"github.com/bldsoft/geos/pkg/utils"
	"github.com/bldsoft/gost/log"
)

type csvDumpMetadata struct {
	entity.PatchedMMDBVersion
	Metadata      *entity.MetaData `json:"metadata"`
	PayloadSHA256 string           `json:"payloadSHA256"`
}

type cachedCSVDump struct {
	data []byte
	meta csvDumpMetadata
}

func (dump *cachedCSVDump) reader(gzipCompress bool) (io.Reader, error) {
	reader := bytes.NewReader(dump.data)
	if gzipCompress {
		return reader, nil
	}
	return gzip.NewReader(reader)
}

type maxmindDBWithCachedCSVDump struct {
	*maxmind.PatchedDatabase
	csvDumper      maxmind.CSVDumper
	csvDump        atomic.Pointer[cachedCSVDump]
	updateMu       sync.Mutex
	csvDumpPath    string
	fileRepository source.FileRepository
}

func withCachedCSVDump[T maxmind.CSVEntity](
	ctx context.Context,
	db *maxmind.PatchedDatabase,
	csvDumpPath string,
	initialLoadsDone <-chan struct{},
) *maxmindDBWithCachedCSVDump {
	res := &maxmindDBWithCachedCSVDump{
		PatchedDatabase: db,
		csvDumper:       maxmind.NewCSVDumper[T](db),
		csvDumpPath:     csvDumpPath + ".gz",
		fileRepository:  source.NewLocalFileRepository(),
	}
	res.initCSVDump(ctx, initialLoadsDone)
	return res
}

func (db *maxmindDBWithCachedCSVDump) initCSVDump(ctx context.Context, initialLoadsDone <-chan struct{}) {
	dump, err := db.loadCSVDump(ctx)
	if err == nil {
		db.csvDump.Store(dump)
		return
	}

	log.FromContext(ctx).InfoWithFields(log.Fields{"err": err}, "Failed to open GeoIP dump")
	go func() {
		if initialLoadsDone != nil {
			select {
			case <-initialLoadsDone:
			case <-ctx.Done():
				return
			}
		}
		err := utils.RunDatabaseUpdate(ctx, func() error {
			db.updateMu.Lock()
			defer db.updateMu.Unlock()
			if db.csvDump.Load() != nil {
				return nil
			}
			return db.updateDump(ctx, true)
		})
		if err != nil {
			log.FromContext(ctx).InfoWithFields(log.Fields{"err": err}, "Failed to update GeoIP dump")
		}
	}()
}

func (db *maxmindDBWithCachedCSVDump) loadCSVDump(ctx context.Context) (*cachedCSVDump, error) {
	r, err := db.fileRepository.Reader(ctx, db.csvDumpPath)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}

	rMeta, err := db.fileRepository.Reader(ctx, db.dumpMetaDataPath())
	if err != nil {
		return nil, err
	}
	defer rMeta.Close()
	var meta csvDumpMetadata
	if err := json.NewDecoder(rMeta).Decode(&meta); err != nil {
		return nil, err
	}
	if meta.Metadata == nil || meta.PayloadSHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) {
		return nil, errors.New("GeoIP dump metadata does not match the cached data")
	}
	return &cachedCSVDump{data: data, meta: meta}, nil
}

func (db *maxmindDBWithCachedCSVDump) CSV(_ context.Context, gzipCompress bool) (io.Reader, error) {
	if dump := db.csvDump.Load(); dump != nil {
		return dump.reader(gzipCompress)
	}
	return nil, ErrGeoIPCSVNotReady
}

func (db *maxmindDBWithCachedCSVDump) WriteCSVTo(_ context.Context, w io.Writer) error {
	if dump := db.csvDump.Load(); dump != nil {
		_, err := w.Write(dump.data)
		return err
	}
	return ErrGeoIPCSVNotReady
}

func (db *maxmindDBWithCachedCSVDump) csvExport(gzipCompress bool) (*entity.Database, error) {
	dump := db.csvDump.Load()
	if dump == nil {
		return nil, ErrGeoIPCSVNotReady
	}
	data, err := dump.reader(gzipCompress)
	if err != nil {
		return nil, err
	}
	meta := *dump.meta.Metadata
	meta.Description = maps.Clone(meta.Description)
	meta.Languages = slices.Clone(meta.Languages)
	return &entity.Database{Data: data, MetaData: meta, Ext: ".csv"}, nil
}

func (db *maxmindDBWithCachedCSVDump) mmdbExport(ctx context.Context) (*entity.Database, error) {
	data, err := db.RawData(ctx)
	if err != nil {
		return nil, err
	}
	var payload []byte
	if buf, ok := data.(*bytes.Buffer); ok {
		payload = buf.Bytes()
	} else {
		payload, err = io.ReadAll(data)
		if err != nil {
			return nil, err
		}
		data = bytes.NewReader(payload)
	}
	meta, err := mmdb.DecodeMetadata(payload)
	if err != nil {
		return nil, err
	}
	return &entity.Database{Data: data, MetaData: *meta, Ext: ".mmdb"}, nil
}

func (db *maxmindDBWithCachedCSVDump) Update(ctx context.Context, force bool) error {
	db.updateMu.Lock()
	defer db.updateMu.Unlock()

	if _, err := db.PatchedDatabase.CheckUpdates(ctx); err != nil {
		return err
	}
	if err := db.PatchedDatabase.Update(ctx, force); err != nil {
		return err
	}
	if filepath.Dir(db.csvDumpPath) == "." {
		return nil
	}

	exists, err := db.fileRepository.Exists(ctx, db.csvDumpPath)
	if err != nil {
		return err
	}
	if dump := db.csvDump.Load(); exists && dump != nil && db.CurrentVersion().Compare(dump.meta.PatchedMMDBVersion) <= 0 {
		return nil
	}
	if err := db.updateDump(ctx, force); err != nil {
		return fmt.Errorf("failed to load GeoIP dump: %w", err)
	}
	return nil
}

func (db *maxmindDBWithCachedCSVDump) updateDump(ctx context.Context, force bool) error {
	log.FromContext(ctx).InfoWithFields(log.Fields{"csv": db.csvDumpPath}, "Updating CSV")

	meta, err := db.MetaData(ctx)
	if err != nil {
		return err
	}
	version := db.CurrentVersion()
	temp := db.csvDumpPath + ".tmp"
	if force {
		_ = db.fileRepository.Remove(ctx, temp)
	}
	tmpFile, err := db.fileRepository.CreateIfNotExists(ctx, temp)
	if err != nil {
		if errors.Is(err, source.ErrFileExists) {
			return utils.ErrUpdateInProgress
		}
		return fmt.Errorf("failed to create temporary file: %w", err)
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = db.fileRepository.Remove(context.WithoutCancel(ctx), temp)
		}
	}()

	var buf bytes.Buffer
	gw := gzip.NewWriter(io.MultiWriter(&buf, tmpFile))
	if err := errors.Join(db.csvDumper.WriteCSVTo(ctx, gw), gw.Close(), tmpFile.Close()); err != nil {
		return err
	}

	data := buf.Bytes()
	dump := &cachedCSVDump{
		data: data,
		meta: csvDumpMetadata{
			PatchedMMDBVersion: version,
			Metadata:           meta,
			PayloadSHA256:      fmt.Sprintf("%x", sha256.Sum256(data)),
		},
	}

	if err := db.fileRepository.Rename(ctx, temp, db.csvDumpPath); err != nil {
		return err
	}
	renamed = true
	if err := db.writeDumpMetadata(ctx, dump.meta); err != nil {
		return err
	}
	db.csvDump.Store(dump)

	log.FromContext(ctx).InfoWithFields(log.Fields{
		"path":    db.csvDumpPath,
		"size MB": len(data) / 1024 / 1024,
	}, "Dump loaded to memory")
	return nil
}

func (db *maxmindDBWithCachedCSVDump) writeDumpMetadata(ctx context.Context, metadata csvDumpMetadata) error {
	data, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	return db.fileRepository.Write(ctx, db.dumpMetaDataPath(), bytes.NewReader(data))
}

func (db *maxmindDBWithCachedCSVDump) currentVersion() entity.PatchedMMDBVersion {
	if dump := db.csvDump.Load(); dump != nil {
		return dump.meta.PatchedMMDBVersion
	}
	return db.CurrentVersion()
}

func (db *maxmindDBWithCachedCSVDump) dumpMetaDataPath() string {
	ext := filepath.Ext(db.csvDumpPath)
	return strings.TrimSuffix(db.csvDumpPath, ext) + ".meta"
}

func (db *maxmindDBWithCachedCSVDump) CheckUpdates(ctx context.Context) (entity.Update[entity.PatchedMMDBVersion], error) {
	updates, err := db.PatchedDatabase.CheckUpdates(ctx)
	if err != nil {
		return entity.Update[entity.PatchedMMDBVersion]{}, err
	}
	if dump := db.csvDump.Load(); dump != nil {
		updates.CurrentVersion = dump.meta.PatchedMMDBVersion
	}
	return updates, nil
}
