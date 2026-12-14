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
	lastErr    atomic.Pointer[string]
}

func newUpdaterWithLastErr(updateFunc func(ctx context.Context, force bool) error) *updaterWithLastErr {
	return &updaterWithLastErr{updateFunc: updateFunc}
}

func (u *updaterWithLastErr) LastErr() *string { return u.lastErr.Load() }

func (u *updaterWithLastErr) Update(ctx context.Context, force bool) error {
	err := u.updateFunc(ctx, force)
	if err != nil {
		errStr := err.Error()
		u.lastErr.Store(&errStr)
		return err
	}
	u.lastErr.Store(nil)
	return nil
}

type updateOptions struct {
	force bool
	async bool
}

type baseUpdateRepository struct {
	source.LocalFileRepository
	lockFileName     string
	autoUpdatePeriod time.Duration
	updater          *updaterWithLastErr
	updateSlot       chan struct{}
	startAfter       <-chan struct{}
}

func NewBaseUpdateRepository(lockFileName string, autoUpdatePeriod time.Duration, update func(ctx context.Context, force bool) error) *baseUpdateRepository {
	return &baseUpdateRepository{
		lockFileName: lockFileName, autoUpdatePeriod: autoUpdatePeriod,
		updater: newUpdaterWithLastErr(update), updateSlot: make(chan struct{}, 1),
	}
}

func (r *baseUpdateRepository) StartUpdate(ctx context.Context) error {
	return r.update(ctx, updateOptions{async: true})
}

func (r *baseUpdateRepository) update(ctx context.Context, opts updateOptions) error {
	select {
	case r.updateSlot <- struct{}{}:
	default:
		return utils.ErrUpdateInProgress
	}

	ok, unlock, err := r.TryLock(ctx, r.lockFileName)
	if err != nil || !ok {
		<-r.updateSlot
		if err != nil {
			return err
		}
		return utils.ErrUpdateInProgress
	}

	run := func(runCtx context.Context) error {
		defer func() { <-r.updateSlot }()
		defer unlock()
		if r.startAfter != nil {
			select {
			case <-r.startAfter:
			case <-runCtx.Done():
				return runCtx.Err()
			}
		}
		return utils.RunDatabaseUpdate(runCtx, func() error {
			return r.updater.Update(runCtx, opts.force)
		})
	}
	if !opts.async {
		return run(ctx)
	}
	var eg errgroup.Group
	eg.Go(func() error { return run(context.WithoutCancel(ctx)) })
	return nil
}

func (r *baseUpdateRepository) IsInProgress() bool { return len(r.updateSlot) != 0 }
func (r *baseUpdateRepository) LastErr() *string   { return r.updater.LastErr() }

func (r *baseUpdateRepository) isInterrupted(ctx context.Context) bool {
	ok, err := r.LocalFileRepository.Exists(ctx, r.lockFileName)
	return err != nil || ok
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
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.startAfter != nil {
			select {
			case <-r.startAfter:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		err := utils.RunDatabaseUpdate(ctx, func() error { return r.updater.Update(ctx, true) })
		if err == nil {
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
			if err := r.update(ctx, updateOptions{}); err != nil {
				log.FromContext(ctx).ErrorfWithFields(log.Fields{"err": err}, "failed to update")
				continue
			}
			log.FromContext(ctx).Infof("auto updated successfully")
		case <-ctx.Done():
			return nil
		}
	}
}
