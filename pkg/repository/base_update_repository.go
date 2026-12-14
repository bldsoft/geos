package repository

import (
	"context"
	"time"

	"github.com/bldsoft/geos/pkg/storage/source"
	"github.com/bldsoft/geos/pkg/utils"
	"github.com/bldsoft/gost/log"
	"github.com/bldsoft/gost/utils/errgroup"
	"go.uber.org/atomic"
)

type updaterWithLastErr struct {
	updateFunc func(ctx context.Context, force bool) error
	inProgress atomic.Bool
	lastErr    atomic.Pointer[string]
}

func newUpdaterWithLastErr(updateFunc func(ctx context.Context, force bool) error) *updaterWithLastErr {
	return &updaterWithLastErr{
		updateFunc: updateFunc,
	}
}

func (u *updaterWithLastErr) LastErr() *string {
	return u.lastErr.Load()
}

func (u *updaterWithLastErr) InProgress() bool {
	return u.inProgress.Load()
}

func (u *updaterWithLastErr) Update(ctx context.Context, force bool) error {
	u.inProgress.Store(true)
	defer u.inProgress.Store(false)
	err := u.updateFunc(ctx, force)
	if err != nil {
		errStr := err.Error()
		u.lastErr.Store(&errStr)
		return err
	}
	u.lastErr.Store(nil)
	return nil
}

type baseUpdateRepository struct {
	source.LocalFileRepository
	lockFileName     string
	autoUpdatePeriod time.Duration
	updater          *updaterWithLastErr
	updateSlot       chan struct{}
}

func NewBaseUpdateRepository(
	lockFileName string,
	autoUpdatePeriod time.Duration,
	update func(ctx context.Context, force bool) error,
) *baseUpdateRepository {
	return &baseUpdateRepository{
		lockFileName:     lockFileName,
		autoUpdatePeriod: autoUpdatePeriod,
		updater:          newUpdaterWithLastErr(update),
		updateSlot:       make(chan struct{}, 1),
	}
}

func (r *baseUpdateRepository) StartUpdate(ctx context.Context) error {
	return r.update(ctx, true)
}

func (r *baseUpdateRepository) update(ctx context.Context, async bool) error {
	select {
	case r.updateSlot <- struct{}{}:
	default:
		return utils.ErrUpdateInProgress
	}

	ok, unlock, err := r.TryLock(ctx, r.lockFileName)
	if !ok {
		<-r.updateSlot
		if err != nil {
			return err
		}
		return utils.ErrUpdateInProgress
	}

	run := func(ctx context.Context) error {
		defer func() { <-r.updateSlot }()
		defer unlock()
		return r.updater.Update(ctx, false)
	}
	if !async {
		return run(ctx)
	}

	var eg errgroup.Group
	eg.Go(func() error { return run(context.WithoutCancel(ctx)) })
	return nil
}

func (r *baseUpdateRepository) IsInProgress() bool {
	return r.updater.InProgress()
}

func (r *baseUpdateRepository) LastErr() *string {
	return r.updater.LastErr()
}

func (r *baseUpdateRepository) isInterrupted(ctx context.Context) bool {
	ok, err := r.LocalFileRepository.Exists(ctx, r.lockFileName)
	if err != nil {
		return true
	}
	return ok
}

func (r *baseUpdateRepository) recoverInterruptedUpdate(ctx context.Context) error {
	select {
	case r.updateSlot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-r.updateSlot }()

	if !r.isInterrupted(ctx) {
		return nil
	}

	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := r.updater.Update(ctx, true); err == nil {
			_ = r.LocalFileRepository.Remove(ctx, r.lockFileName)
			return nil
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (r *baseUpdateRepository) Run(ctx context.Context) error {
	if err := r.recoverInterruptedUpdate(ctx); err != nil {
		return err
	}

	if r.autoUpdatePeriod == 0 {
		return nil
	}

	ticker := time.NewTicker(r.autoUpdatePeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			err := r.update(ctx, false)
			if err != nil {
				log.FromContext(ctx).ErrorfWithFields(log.Fields{
					"err": err,
				}, "failed to update")
				continue
			}
			log.FromContext(ctx).Infof("auto updated successfully")
		case <-ctx.Done():
			return nil
		}
	}
}
