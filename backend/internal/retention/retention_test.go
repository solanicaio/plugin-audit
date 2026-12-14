package retention

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/openeverest/plugin-audit/backend/internal/store"
)

type fakeStore struct {
	deleted       int64
	deleteCalls   int
	maintenance   int
	deleteError   error
	maintainError error
	pending       bool
	limit         int
	before        time.Time
}

func TestRunOnceWithConcurrentIngestion(t *testing.T) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now().UTC()
	for i := range 200 {
		event := store.Event{
			Name:       "old-" + time.Duration(i).String(),
			Cursor:     time.Duration(i).String(),
			Type:       "instance.updated",
			OccurredAt: now.Add(-48 * time.Hour),
			Envelope:   json.RawMessage(`{"kind":"Instance"}`),
		}
		if err := st.Insert(t.Context(), &event); err != nil {
			t.Fatal(err)
		}
	}

	var writers sync.WaitGroup
	writers.Add(1)
	go func() {
		defer writers.Done()
		for i := range 50 {
			event := store.Event{
				Name:       "new-" + time.Duration(i).String(),
				Cursor:     "new-" + time.Duration(i).String(),
				Type:       "instance.updated",
				OccurredAt: now,
				Envelope:   json.RawMessage(`{"kind":"Instance"}`),
			}
			if err := st.Insert(t.Context(), &event); err != nil {
				t.Errorf("insert: %v", err)
			}
		}
	}()

	policy := testPolicy()
	policy.BatchSize = 25
	policy.MaxDeletesPerRun = 100
	result, err := RunOnce(t.Context(), st, policy, now)
	if err != nil {
		t.Fatal(err)
	}
	writers.Wait()
	capacity, err := st.Capacity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Deleted != 100 {
		t.Fatalf("deleted = %d, want 100", result.Deleted)
	}
	if capacity.Rows != 150 {
		t.Fatalf("rows after concurrent cleanup = %d, want 150", capacity.Rows)
	}
}

func (s *fakeStore) DeleteBefore(
	_ context.Context,
	before time.Time,
	limit int,
) (int64, error) {
	s.deleteCalls++
	s.before = before
	s.limit = limit
	if s.deleteError != nil {
		return 0, s.deleteError
	}
	deleted := s.deleted
	if deleted > int64(limit) {
		deleted = int64(limit)
	}
	s.deleted -= deleted
	if deleted > 0 {
		s.pending = true
	}
	return deleted, nil
}

func (s *fakeStore) Maintenance(context.Context) error {
	s.maintenance++
	if err := s.maintainError; err != nil {
		return err
	}
	s.pending = false
	return nil
}

func (s *fakeStore) MaintenancePending(context.Context) (bool, error) {
	return s.pending, nil
}

func testPolicy() Policy {
	return Policy{
		Enabled:          true,
		MaxAge:           24 * time.Hour,
		Interval:         time.Hour,
		BatchSize:        100,
		MaxDeletesPerRun: 250,
	}
}

func TestRunOnceDeletesWithinBatchBudgetAndMaintains(t *testing.T) {
	store := &fakeStore{deleted: 1000}
	now := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)
	result, err := RunOnce(t.Context(), store, testPolicy(), now)
	if err != nil {
		t.Fatal(err)
	}
	if result.Deleted != 250 || store.deleted != 750 {
		t.Fatalf("deleted %d, remaining %d", result.Deleted, store.deleted)
	}
	if store.deleteCalls != 3 || store.maintenance != 1 {
		t.Fatalf("delete calls %d, maintenance %d", store.deleteCalls, store.maintenance)
	}
	if !result.Before.Equal(now.Add(-24 * time.Hour)) {
		t.Fatalf("cutoff = %s", result.Before)
	}
	if store.limit != 50 {
		t.Fatalf("last batch = %d, want 50", store.limit)
	}
}

func TestRunOnceSkipsMaintenanceWithoutDeletedRows(t *testing.T) {
	store := &fakeStore{}
	result, err := RunOnce(t.Context(), store, testPolicy(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if result.Deleted != 0 || store.maintenance != 0 {
		t.Fatalf("result %+v, maintenance %d", result, store.maintenance)
	}
}

func TestRunOnceReportsDeleteAndMaintenanceFailures(t *testing.T) {
	t.Run("delete", func(t *testing.T) {
		store := &fakeStore{deleteError: errors.New("delete failed")}
		_, err := RunOnce(t.Context(), store, testPolicy(), time.Now())
		if err == nil {
			t.Fatal("missing delete error")
		}

		if store.maintenance != 0 {
			t.Fatal("maintenance ran after a failed delete")
		}
	})
	t.Run("maintenance", func(t *testing.T) {
		store := &fakeStore{
			deleted:       1,
			maintainError: errors.New("maintenance failed"),
		}
		result, err := RunOnce(t.Context(), store, testPolicy(), time.Now())
		if err == nil || result.Deleted != 1 {
			t.Fatalf("result %+v, error %v", result, err)
		}
	})
}

func TestRunOnceRetriesPendingMaintenanceWithoutNewDeletes(t *testing.T) {
	store := &fakeStore{pending: true}
	result, err := RunOnce(t.Context(), store, testPolicy(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if result.Deleted != 0 || store.maintenance != 1 || store.pending {
		t.Fatalf("result %+v, maintenance %d, pending %t",
			result, store.maintenance, store.pending)
	}
}

func TestPolicyRequiresExplicitBoundWhenEnabled(t *testing.T) {
	policy := testPolicy()
	policy.MaxAge = 0
	if err := policy.Validate(); err == nil {
		t.Fatal("zero max age accepted")
	}
	disabled := policy
	disabled.Enabled = false
	disabled.MaxAge = 0
	disabled.Interval = 0
	disabled.BatchSize = 0
	disabled.MaxDeletesPerRun = 0
	if err := disabled.Validate(); err != nil {
		t.Fatalf("disabled policy validated destructive fields: %v", err)
	}
}
