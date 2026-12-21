package platform

import (
	"context"
	"log"
	"time"


	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
)

const (
	provisionWorkers  = 2
	reconcileWorkers  = 8
	discoveryTimeout  = 3 * time.Second
	provisionTimeout  = 10 * time.Second
	reconcileTimeout  = 2 * time.Minute
	nativeWorkTimeout = 25 * time.Second
)

type Reconciler struct {
	sessions        *session.Store
	bridge          *Bridge
	interval        time.Duration
	nudges          chan string
	PrepareWorktree func(context.Context, session.Root) error
	ReconcileWork   func(context.Context, session.Root) error
}

func NewReconciler(store *session.Store, bridge *Bridge) *Reconciler {
	return &Reconciler{sessions: store, bridge: bridge, interval: 5 * time.Second, nudges: make(chan string, 32)}
}

// Nudge schedules a best-effort check after an admission commits. It never
// waits for reconciliation; polling recovers any dropped nudges.
func (r *Reconciler) Nudge(rootID string) {
	select {
	case r.nudges <- rootID:
	default:
	}
}

func (r *Reconciler) Run(ctx context.Context) error {
	return r.run(ctx, r.sessions.Roots, r.provisionRoot, r.reconcileRoot)
}

func (r *Reconciler) run(ctx context.Context, discover func(context.Context) ([]session.Root, error), provision func(context.Context, string) bool, reconcile func(context.Context, string)) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	type lane struct {
		pending        []string
		running, limit int
		timeout        time.Duration
	}
	type completion struct {
		rootID    string
		lane      *lane
		reconcile bool
	}
	// Separate claim creation from slow work on existing workers. A full
	// maintenance lane must not delay allocating a new root's sandbox.
	startups := lane{limit: provisionWorkers, timeout: provisionTimeout}
	maintenance := lane{limit: reconcileWorkers, timeout: reconcileTimeout}
	scheduled := make(map[string]struct{})
	completed := make(chan completion, provisionWorkers+reconcileWorkers)
	discovered := make(chan []session.Root, 1)

	scanning := false
	scan := func() {
		if scanning {
			return
		}
		scanning = true
		go func() {
			scanCtx, cancel := context.WithTimeout(ctx, discoveryTimeout)
			defer cancel()
			roots, err := discover(scanCtx)
			if err != nil && ctx.Err() == nil {
				log.Printf("session reconciliation discovery: %v", err)
			}
			select {
			case discovered <- roots:
			case <-ctx.Done():
			}
		}()
	}
	enqueue := func(rootID string, l *lane) {
		if _, exists := scheduled[rootID]; exists {
			return
		}
		scheduled[rootID] = struct{}{}
		l.pending = append(l.pending, rootID)
	}
	dispatch := func(l *lane) {
		for l.running < l.limit && len(l.pending) > 0 && ctx.Err() == nil {
			rootID := l.pending[0]
			l.pending[0] = ""
			l.pending = l.pending[1:]
			l.running++
			go func() {
				workCtx, cancel := context.WithTimeout(ctx, l.timeout)
				defer cancel()
				result := completion{rootID: rootID, lane: l}
				if workCtx.Err() == nil {
					if l == &startups {
						result.reconcile = provision(workCtx, rootID)
					} else {
						reconcile(workCtx, rootID)
					}
				}
				select {
				case completed <- result:
				case <-ctx.Done():
				}
			}()
		}
	}

	scan()
	for {
		dispatch(&startups)
		dispatch(&maintenance)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			scan()
		case rootID := <-r.nudges:
			enqueue(rootID, &startups)
		case roots := <-discovered:
			scanning = false
			for _, root := range roots {
				if root.ClaimUID == "" && root.State != "expiring" && root.Phase != "failed" {
					enqueue(root.ID, &startups)
				} else {
					enqueue(root.ID, &maintenance)
				}
			}
		case result := <-completed:
			result.lane.running--
			delete(scheduled, result.rootID)
			if result.reconcile {
				enqueue(result.rootID, &maintenance)
			}
		}
	}
}

func (r *Reconciler) provisionRoot(ctx context.Context, rootID string) bool {
	// BeginExpiry also returns the current row when no transition is due.
	root, _, err := r.sessions.BeginExpiry(ctx, rootID)
	if err != nil || root.State == "expired" {
		return false
	}
	if root.State == "expiring" || root.ClaimUID != "" {
		return true
	}
	return r.ensureClaim(ctx, &root)
}

func (r *Reconciler) ensureClaim(ctx context.Context, root *session.Root) bool {
	if err := r.bridge.EnsureScaleTarget(ctx, *root); err != nil {
		return false
	}
	claimUID, _, err := r.bridge.EnsureClaim(ctx, *root)
	if err != nil || root.ClaimUID != "" && root.ClaimUID != claimUID {
		return false
	}
	if root.ClaimUID == "" {
		if err := r.sessions.RecordClaim(ctx, root.ID, claimUID); err != nil {
			return false
		}
		root.ClaimUID = claimUID
	}
	return true
}

func (r *Reconciler) reconcileRoot(ctx context.Context, rootID string) {
	root, _, err := r.sessions.BeginExpiry(ctx, rootID)
	if err != nil || root.State == "expired" {
		return
	}
	if root.State == "expiring" {
		claimGone, err := r.bridge.DeleteClaim(ctx, root)
		if err != nil {
			log.Printf("session %s: delete expired claim: %v", root.ID, err)
			return
		}
		if claimGone && r.bridge.DeleteScaleTarget(ctx, root) == nil {
			_ = r.sessions.FinishExpiry(ctx, root.ID)
		}
		return
	}
	if !r.ensureClaim(ctx, &root) {
		return
	}
	if err = r.bridge.ObserveReplicas(ctx, root); err != nil {
		log.Printf("session %s: report replicas: %v", root.ID, err)
		return
	}
	desired, err := r.bridge.DesiredReplicas(ctx, root)
	if err != nil {
		log.Printf("session %s: read desired replicas: %v", root.ID, err)
		return
	}
	if desired > 0 || root.State == "active" {
		if err = r.bridge.SetClaimMode(ctx, root, "Running"); err != nil {
			log.Printf("session %s: set running mode: %v", root.ID, err)
			return
		}
	}
	if root.State == "parked" && desired == 0 {
		return
	}
	pod, err := r.bridge.resolveWorkerPod(ctx, root)
	if err != nil {
		log.Printf("session %s: resolve worker pod: %v", root.ID, err)
		return
	}
	if pod.claimUID != root.ClaimUID {
		return
	}
	generation, err := r.bridge.BootstrapWorker(ctx, root, pod)
	if err != nil {
		log.Printf("session %s: bootstrap worker: %v", root.ID, err)
		return
	}
	generation, err = r.bridge.nativeReady(ctx, pod, root.ID, generation)
	if err != nil {
		log.Printf("session %s: verify native readiness: %v", root.ID, err)
		return
	}
	ip, sandbox, claim := pod.ip, pod.sandboxUID, pod.claimUID
	if claim != root.ClaimUID || ip == "" || sandbox == "" || generation == "" {
		return
	}
	if root.Generation != generation || root.SandboxUID != sandbox {
		if err = r.sessions.AdoptWorker(ctx, root, sandbox, generation); err != nil {
			log.Printf("session %s: adopt worker: %v", root.ID, err)
			return
		}
		root.Generation, root.SandboxUID = generation, sandbox
		root.State = "active"
	}
	if root.Phase == "preparing" && r.PrepareWorktree != nil {
		if err = r.PrepareWorktree(ctx, root); err != nil {
			log.Printf("session %s: prepare worktree: %v", root.ID, err)
			return
		}
		root, err = r.sessions.Root(ctx, root.ID)
		if err != nil {
			return
		}
	}
	if root.Phase == "prepared" && r.ReconcileWork != nil {
		workCtx, cancel := context.WithTimeout(ctx, nativeWorkTimeout)
		err = r.ReconcileWork(workCtx, root)
		cancel()
		if err != nil {
			log.Printf("session %s: reconcile work: %v", root.ID, err)
			return
		}
	}
	if root.State != "active" || desired > 0 {
		return
	}
	ok, err := r.sessions.BeginSuspend(ctx, root.ID, r.bridge.idleGrace)
	if err != nil || !ok {
		return
	}
	current, err := r.sessions.Root(ctx, root.ID)
	if err == nil {
		current.State = "suspending"
		err = r.bridge.SetClaimMode(ctx, current, "Suspended")
	}
	// Once BeginSuspend commits, release its fence even if the attempt was
	// canceled. EndSuspend still rejects a concurrent wake or expiry.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discoveryTimeout)
	defer cancel()
	if err := r.sessions.EndSuspend(finishCtx, root.ID, err == nil); err != nil {
		log.Printf("session %s: finish suspend: %v", root.ID, err)
	}
}
