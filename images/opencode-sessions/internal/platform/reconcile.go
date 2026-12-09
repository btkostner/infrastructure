package platform

import (
	"context"
	"log"
	"time"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
)

type Reconciler struct {
	sessions        *session.Store
	bridge          *Bridge
	interval        time.Duration
	PrepareWorktree func(context.Context, session.Root) error
	ReconcileWork   func(context.Context, session.Root) error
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
		if root.State != "expiring" {
			current, expired, err := r.sessions.BeginExpiry(ctx, root.ID)
			if err != nil {
				continue
			}
			if expired {
				root = current
			}
		}
		if root.State == "expiring" {
			claimGone, err := r.bridge.DeleteClaim(ctx, root)
			if err != nil {
				log.Printf("session %s: delete expired claim: %v", root.ID, err)
				continue
			}
			if !claimGone {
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
		if err := r.bridge.EnsureScaleTarget(ctx, root); err != nil {
			continue
		}
		claimUID, _, err := r.bridge.EnsureClaim(ctx, root)
		if err != nil {
			continue
		}
		if root.ClaimUID != "" && root.ClaimUID != claimUID {
			continue
		}
		if root.ClaimUID == "" {
			if err = r.sessions.RecordClaim(ctx, root.ID, claimUID); err != nil {
				continue
			}
			root.ClaimUID = claimUID
		}
		if err = r.bridge.ObserveReplicas(ctx, root); err != nil {
			log.Printf("session %s: report replicas: %v", root.ID, err)
			continue
		}
		desired, err := r.bridge.DesiredReplicas(ctx, root)
		if err != nil {
			log.Printf("session %s: read desired replicas: %v", root.ID, err)
			continue
		}
		if desired > 0 || root.State == "active" {
			if err = r.bridge.SetClaimMode(ctx, root, "Running"); err != nil {
				log.Printf("session %s: set running mode: %v", root.ID, err)
				continue
			}
		}

		if root.State == "parked" && desired == 0 {
			continue
		}
		ip, sandbox, claim, err := r.bridge.ResolveWorkerPod(ctx, root)
		if err != nil {
			log.Printf("session %s: resolve worker pod: %v", root.ID, err)
			continue
		}
		if claim != root.ClaimUID {
			continue
		}
		generation, err := r.bridge.BootstrapWorker(ctx, root, ip)
		if err != nil {
			log.Printf("session %s: bootstrap worker: %v", root.ID, err)
			continue
		}
		// Bootstrap acknowledges native startup; read it again through the
		// authenticated readiness path before committing generation adoption.
		generation, err = r.bridge.nativeReady(ctx, ip, root.ID, generation)
		if err != nil {
			log.Printf("session %s: verify native readiness: %v", root.ID, err)
			continue
		}
		if root.Generation != generation || root.SandboxUID != sandbox {
			if err = r.sessions.AdoptWorker(ctx, root, sandbox, generation); err != nil {
				log.Printf("session %s: adopt worker: %v", root.ID, err)
				continue
			}
			root.Generation, root.SandboxUID = generation, sandbox
			root.State = "active"
		}
		if root.Phase == "preparing" && r.PrepareWorktree != nil {
			if err = r.PrepareWorktree(ctx, root); err != nil {
				log.Printf("session %s: prepare worktree: %v", root.ID, err)
				continue
			}
			root, err = r.sessions.Root(ctx, root.ID)
			if err != nil {
				continue
			}
		}
		if root.Phase == "prepared" && r.ReconcileWork != nil {
			if err = r.ReconcileWork(ctx, root); err != nil {
				log.Printf("session %s: reconcile work: %v", root.ID, err)
				continue
			}
		}
		if root.State != "active" || desired > 0 {
			continue
		}
		if ok, err := r.sessions.BeginSuspend(ctx, root.ID, r.bridge.idleGrace); err != nil {
			continue
		} else if ok {
			current, getErr := r.sessions.Root(ctx, root.ID)
			if getErr != nil {
				continue
			}
			current.State = "suspending"
			if err = r.bridge.SetClaimMode(ctx, current, "Suspended"); err != nil {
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
