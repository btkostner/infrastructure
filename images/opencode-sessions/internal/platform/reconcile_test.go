package platform

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
)

func TestReconcileSlowRootDoesNotBlockAdmissionAndIsSingleFlight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Reconciler{interval: 10 * time.Millisecond, nudges: make(chan string, 32)}
	oldRoot := "slow-existing-root"
	newRoot := "newly-admitted-root"
	var discoveries atomic.Int32
	repeatedScans := make(chan struct{})
	startedSlow := make(chan struct{})
	workerCanceled := make(chan struct{})
	startedNew := make(chan struct{})
	var activeSlow atomic.Int32
	var workerCancelOnce sync.Once
	var slowCalls atomic.Int32
	var slowStart sync.Once
	done := make(chan error, 1)
	go func() {
		done <- r.run(ctx, func(context.Context) ([]session.Root, error) {
			if discoveries.Add(1) == 3 {
				close(repeatedScans)
			}
			return []session.Root{{ID: oldRoot, ClaimUID: "claimed"}}, nil
		}, func(ctx context.Context, rootID string) bool {
			if rootID == newRoot {
				if _, ok := ctx.Deadline(); !ok {
					t.Errorf("provision context has no deadline")
				}
				close(startedNew)
			}
			return true
		}, func(ctx context.Context, rootID string) {
			if rootID != oldRoot {
				return
			}
			slowCalls.Add(1)
			if _, ok := ctx.Deadline(); !ok {
				t.Errorf("reconcile context has no deadline")
			}
			if activeSlow.Add(1) != 1 {
				t.Errorf("same-root reconciliation overlapped")
			}
			slowStart.Do(func() { close(startedSlow) })
			select {
			case <-ctx.Done():
				workerCancelOnce.Do(func() { close(workerCanceled) })
			case <-time.After(time.Second):
				t.Errorf("in-flight reconcile context was not canceled")
			}
			activeSlow.Add(-1)
		})
	}()

	select {
	case <-startedSlow:
	case <-time.After(time.Second):
		t.Fatal("slow root did not start")
	}
	// Repeated nudges for the in-flight root must not start another attempt.
	r.Nudge(oldRoot)
	r.Nudge(oldRoot)
	// This admission must dispatch in the independent startup lane while the
	// existing root remains blocked in maintenance.
	r.Nudge(newRoot)
	select {
	case <-startedNew:
	case <-time.After(time.Second):
		t.Fatal("newly admitted root was blocked by the slow root")
	}
	select {
	case <-repeatedScans:
	case <-time.After(time.Second):
		t.Fatal("reconciliation discovery did not revisit the in-flight root")
	}
	if got := slowCalls.Load(); got != 1 {
		t.Fatalf("same-root reconcile calls = %d, want 1 while first is in flight", got)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("scheduler did not stop after cancellation")
	}
	select {
	case <-workerCanceled:
	case <-time.After(time.Second):
		t.Fatal("in-flight worker did not observe cancellation")
	}
}
