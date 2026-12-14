package retention

import (
	"context"
	"errors"
	"fmt"
	"time"
)

type Store interface {
	DeleteBefore(context.Context, time.Time, int) (int64, error)
	Maintenance(context.Context) error
	MaintenancePending(context.Context) (bool, error)
}

type Policy struct {
	Enabled          bool
	MaxAge           time.Duration
	Interval         time.Duration
	BatchSize        int
	MaxDeletesPerRun int64
}

type Result struct {
	Deleted int64
	Before  time.Time
}

func (p Policy) Validate() error {
	switch {
	case !p.Enabled:
		return nil
	case p.MaxAge <= 0:
		return errors.New("retention max age must be positive when retention is enabled")
	case p.Interval <= 0:
		return errors.New("retention interval must be positive")
	case p.BatchSize <= 0:
		return errors.New("retention batch size must be positive")
	case p.MaxDeletesPerRun <= 0:
		return errors.New("retention maximum deletes per run must be positive")
	default:
		return nil
	}
}

func Run(
	ctx context.Context,
	store Store,
	policy Policy,
	now func() time.Time,
	completed func(Result, error),
) {
	if err := policy.Validate(); err != nil {
		if completed != nil {
			completed(Result{}, err)
		}
		return
	}
	if !policy.Enabled {
		return
	}
	run := func() {
		result, err := RunOnce(ctx, store, policy, now())
		if completed != nil {
			completed(result, err)
		}
	}
	run()
	ticker := time.NewTicker(policy.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

func RunOnce(
	ctx context.Context,
	store Store,
	policy Policy,
	now time.Time,
) (Result, error) {
	if err := policy.Validate(); err != nil {
		return Result{}, err
	}
	if !policy.Enabled {
		return Result{}, nil
	}
	result := Result{Before: now.UTC().Add(-policy.MaxAge)}
	pending, err := store.MaintenancePending(ctx)
	if err != nil {
		return result, fmt.Errorf("read maintenance state: %w", err)
	}
	if pending {
		if err := store.Maintenance(ctx); err != nil {
			return result, fmt.Errorf("retry pending database maintenance: %w", err)
		}
	}
	for result.Deleted < policy.MaxDeletesPerRun {
		remaining := policy.MaxDeletesPerRun - result.Deleted
		limit := policy.BatchSize
		if int64(limit) > remaining {
			limit = int(remaining)
		}
		deleted, err := store.DeleteBefore(ctx, result.Before, limit)
		result.Deleted += deleted
		if err != nil {
			return result, fmt.Errorf("delete retained events: %w", err)
		}
		if deleted < int64(limit) {
			break
		}
	}
	if result.Deleted == 0 {
		return result, nil
	}
	if err := store.Maintenance(ctx); err != nil {
		return result, fmt.Errorf("maintain database after retention: %w", err)
	}
	return result, nil
}
