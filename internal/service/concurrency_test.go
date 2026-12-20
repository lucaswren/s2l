package service

import (
	"context"
	"errors"
	"fmt"
	"github.com/lucaswren/s2l/internal/model"
	"github.com/lucaswren/s2l/internal/singbox"
	"github.com/lucaswren/s2l/internal/store"
	"path/filepath"
	"testing"
	"time"
)

func TestStartReadsStateAfterSharedLifecycleTransaction(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := NewMappingService(st, nil, nil, nil)
	s.lifecycleMu.Lock()
	locked := true
	defer func() {
		if locked {
			s.lifecycleMu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() { done <- s.Start("late-mapping") }()
	select {
	case err := <-done:
		t.Fatalf("start bypassed shared transaction: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	// Simulate the preceding transaction committing the active state. Start
	// must observe this mapping, rather than the pre-commit 'not found' state.
	if err := st.UpsertMapping(model.TunnelMapping{ID: "late-mapping", Status: model.StatusRunning, TableID: 254}); err != nil {
		t.Fatal(err)
	}
	s.lifecycleMu.Unlock()
	locked = false
	select {
	case err := <-done:
		m, _ := st.GetMapping("late-mapping")
		if err == nil || m.Status != model.StatusError {
			t.Fatal("start used stale state", err, m)
		}
	case <-time.After(time.Second):
		t.Fatal("start did not resume after transaction")
	}
}

func TestIndependentMappingLockAndStatusRemainResponsive(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := NewMappingService(st, singbox.NewManager(""), nil, nil)
	s.stateGate.RLock()
	defer s.stateGate.RUnlock()
	unlock := s.lockMapping("slow-mapping")
	defer unlock()
	done := make(chan struct{})
	go func() { unlock := s.lockMapping("other-mapping"); unlock(); _ = s.Status(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("one mapping's operation blocked unrelated locks or status")
	}
}

func TestUnknownMappingOperationsReleaseLocks(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := &MappingService{store: st}
	for i := range 1000 {
		if err := s.Stop(fmt.Sprintf("missing-%d", i)); err == nil {
			t.Fatal("stop accepted an unknown mapping")
		}
	}
	if len(s.operationLocks) != 0 {
		t.Fatalf("retained %d locks", len(s.operationLocks))
	}
}

func TestMappingLockCancellationPreservesOwner(t *testing.T) {
	s := &MappingService{}
	unlock := s.lockMapping("m")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.acquireMappingLock(ctx, "m"); !errors.Is(err, context.Canceled) {
		t.Fatalf("lock cancellation: %v", err)
	}
	if entry := s.operationLocks["m"]; entry == nil || entry.users != 1 {
		t.Fatal("cancellation discarded the active owner's lock")
	}
	unlock()
	if len(s.operationLocks) != 0 {
		t.Fatal("released lock remained registered")
	}
}

func TestCanceledStartReleasesSlotAndMappingLock(t *testing.T) {
	s := &MappingService{startSlots: make(chan struct{}, concurrentStarts)}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.StartContext(ctx, "waiting"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if len(s.startSlots) != 0 || len(s.operationLocks) != 0 {
		t.Fatal("canceled start leaked resources")
	}
}

func TestRuntimePreparationUnlocksOnlySharedLifecycle(t *testing.T) {
	s := &MappingService{startSlots: make(chan struct{}, concurrentStarts)}
	s.stateGate.RLock()
	defer s.stateGate.RUnlock()
	unlock := s.lockMapping("a")
	defer unlock()
	s.lifecycleMu.Lock()
	injected := errors.New("prepare failed")
	err := s.prepareRuntime(func() error {
		if !s.lifecycleMu.TryLock() {
			t.Fatal("unrelated lifecycle blocked")
		}
		s.lifecycleMu.Unlock()
		if s.stateGate.TryLock() {
			t.Fatal("configuration edit during prepare")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		if _, err := s.acquireMappingLock(ctx, "a"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("same mapping was not reserved")
		}
		return injected
	})
	if !errors.Is(err, injected) || s.lifecycleMu.TryLock() {
		t.Fatal("rollback lost transaction lock")
	}
	s.lifecycleMu.Unlock()
}
