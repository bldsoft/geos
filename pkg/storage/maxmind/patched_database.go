package maxmind

import (
	"context"
	"net/netip"

	"github.com/bldsoft/geos/pkg/entity"
)

type PatchedDatabase struct {
	*MultiMaxMindDB
	db     *MaxmindDatabase
	custom *CustomDatabase
}

func NewPatchedDatabase(db *MaxmindDatabase) *PatchedDatabase {
	return &PatchedDatabase{
		MultiMaxMindDB: NewMultiMaxMindDB(db),
		db:             db,
	}
}

func (db *PatchedDatabase) SetCustom(custom *CustomDatabase) *PatchedDatabase {
	db.custom = custom
	if custom != nil {
		db.Add(custom)
	}
	return db
}

func (db *PatchedDatabase) Lookup(ctx context.Context, ip netip.Addr, result any) error {
	return db.MultiMaxMindDB.Lookup(ctx, ip, result)
}

func (db *PatchedDatabase) Update(ctx context.Context, force bool) error {
	if err := db.db.Update(ctx, force); err != nil {
		return err
	}
	if db.custom != nil {
		if err := db.custom.Update(ctx, force); err != nil {
			return err
		}
	}

	db.mergeMu.Lock()
	db.merged = nil
	db.mergeMu.Unlock()
	return nil
}

func (db *PatchedDatabase) CurrentVersion() entity.PatchedMMDBVersion {
	res := entity.PatchedMMDBVersion{DB: db.db.CurrentVersion()}
	if db.custom != nil {
		patch := entity.ModTimeVersion(db.custom.CurrentVersion())
		res.Patch = &patch
	}
	return res
}

func (db *PatchedDatabase) CheckUpdates(ctx context.Context) (entity.Update[entity.PatchedMMDBVersion], error) {
	dbUpdate, err := db.db.CheckUpdates(ctx)
	if err != nil {
		return entity.Update[entity.PatchedMMDBVersion]{}, err
	}
	res := entity.Update[entity.PatchedMMDBVersion]{
		CurrentVersion: entity.PatchedMMDBVersion{DB: dbUpdate.CurrentVersion},
		RemoteVersion:  entity.PatchedMMDBVersion{DB: dbUpdate.RemoteVersion},
	}

	if db.custom != nil {
		customUpdate, err := db.custom.CheckUpdates(ctx)
		if err != nil {
			return entity.Update[entity.PatchedMMDBVersion]{}, err
		}
		res.CurrentVersion.Patch = (*entity.ModTimeVersion)(&customUpdate.CurrentVersion)
		res.RemoteVersion.Patch = (*entity.ModTimeVersion)(&customUpdate.RemoteVersion)
	}

	return res, nil
}
