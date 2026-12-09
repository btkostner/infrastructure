package platform

import (
	"context"
	"log"
	"time"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

type Reconciler struct {
	sessions *session.Store
	bridge   *Bridge
	interval time.Duration
}

func NewReconciler(store *session.Store, bridge *Bridge) *Reconciler {
	return &Reconciler{sessions: store, bridge: bridge, interval: 5 * time.Second}
}
func (r *Reconciler) Run(ctx context.Context) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		if err := r.Step(ctx); err != nil {
			log.Printf("session reconciliation: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
func (r *Reconciler) Step(ctx context.Context) error {
	roots, err := r.sessions.Roots(ctx)
	if err != nil {
		return err
	}
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if root.State == "expiring" {
			if err := r.bridge.DeleteClaim(ctx, root); err != nil && !apierrors.IsNotFound(err) {
				continue
			}
			if err := r.bridge.DeleteScaleTarget(ctx, root); err != nil {
				continue
			}
			if err := r.sessions.FinishExpiry(ctx, root.ID); err != nil {
				continue
			}
			continue
		}
		if root.State == "expired" {
			continue
		}
		if _, ok, err := r.sessions.BeginExpiry(ctx, root.ID); err != nil {
			continue
		} else if ok {
			root.State = "expiring"
			if err = r.bridge.DeleteClaim(ctx, root); err != nil && !apierrors.IsNotFound(err) {
				continue
			}
			if err = r.bridge.DeleteScaleTarget(ctx, root); err != nil {
				continue
			}
			_ = r.sessions.FinishExpiry(ctx, root.ID)
			continue
		}
		active, err := r.sessions.Demand(ctx, root.ID)
		if err != nil {
			continue
		}
		if active && root.State == "active" && root.SandboxUID != "" {
			if err = r.bridge.SetOperatingMode(ctx, root, "Running"); err != nil {
				continue
			}
		}
		_, _, _, podUID, err := r.bridge.ResolveReadyWorker(ctx, root)
		if err != nil {
			continue
		}
		if root.Generation != "" && root.Generation != podUID {
			continue
		}
		if active {
			if err = r.sessions.CompleteWake(ctx, root.ID); err != nil {
				continue
			}
		}
		if root.State != "active" {
			continue
		}
		if ok, err := r.sessions.BeginSuspend(ctx, root.ID); err != nil {
			continue
		} else if ok {
			if err = r.bridge.SetOperatingMode(ctx, root, "Suspended"); err != nil {
				_ = r.sessions.EndSuspend(ctx, root.ID, false)
				continue
			}
			if err = r.sessions.EndSuspend(ctx, root.ID, true); err != nil {
				continue
			}
		}
	}
	return nil
}
