package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/gateway"
	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/platform"
	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/worker"
	"github.com/btkostner/infrastructure/images/opencode-sessions/migrations"
	"github.com/btkostner/infrastructure/images/opencode-sessions/notifications"

	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

type config struct {
	database, frontURL, frontPassword, workerMaster, pilotURL, projects, namespace, pool string
	idleGrace                                                                            time.Duration
}

func loadConfig() (config, error) {
	get := func(k string) string { return strings.TrimSpace(os.Getenv(k)) }
	c := config{database: get("DATABASE_URL"), frontURL: get("OPENCODE_FRONT_URL"), frontPassword: get("OPENCODE_FRONT_PASSWORD"), workerMaster: get("OPENCODE_WORKER_PASSWORD"), pilotURL: get("OPENCODE_PILOT_URL"), projects: get("OPENCODE_PROJECTS_JSON"), namespace: get("OPENCODE_WORKER_NAMESPACE"), pool: get("OPENCODE_SANDBOX_TEMPLATE")}
	for key, value := range map[string]string{"DATABASE_URL": c.database, "OPENCODE_FRONT_URL": c.frontURL, "OPENCODE_FRONT_PASSWORD": c.frontPassword, "OPENCODE_WORKER_PASSWORD": c.workerMaster, "OPENCODE_PILOT_URL": c.pilotURL, "OPENCODE_PROJECTS_JSON": c.projects, "OPENCODE_WORKER_NAMESPACE": c.namespace, "OPENCODE_SANDBOX_TEMPLATE": c.pool} {
		if value == "" {
			return c, errors.New(key + " is required")
		}
	}
	grace, err := parseIdleGrace(get("OPENCODE_IDLE_GRACE"))
	if err != nil {
		return c, err
	}
	c.idleGrace = grace
	if parsed, err := url.Parse(c.pilotURL); err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.Path != "" {
		return c, errors.New("OPENCODE_PILOT_URL must be an HTTPS origin without a path")
	}
	var projects map[string]string
	if e := json.Unmarshal([]byte(c.projects), &projects); e != nil || len(projects) == 0 {
		return c, errors.New("OPENCODE_PROJECTS_JSON must map canonical front directories to Git sources")
	}
	for root, source := range projects {
		if !strings.HasPrefix(root, "/") || source == "" {
			return c, errors.New("project catalog entries require absolute directories and nonempty Git URLs")
		}
	}
	return c, nil
}
func main() {
	if len(os.Args) > 1 && os.Args[1] == "worker" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if e := worker.New().Run(ctx); e != nil && !errors.Is(e, http.ErrServerClosed) {
			log.Fatal(e)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if e := run(ctx); e != nil {
		log.Fatal(e)
	}
}
func run(ctx context.Context) error {
	c, e := loadConfig()
	if e != nil {
		return e
	}
	db, e := pgxpool.New(ctx, c.database)
	if e != nil {
		return e
	}
	defer db.Close()
	store := session.New(db)
	if e = store.Migrate(ctx, migrations.Initial); e != nil {
		return e
	}
	restConfig, e := rest.InClusterConfig()
	if e != nil {
		return e
	}
	restConfig.QPS = 20
	restConfig.Burst = 30
	kube, e := dynamic.NewForConfig(restConfig)
	if e != nil {
		return e
	}
	bridge := platform.NewBridge(kube, store, c.namespace, c.pool, c.workerMaster, c.idleGrace)
	handler := gateway.New(store, bridge, gateway.Config{FrontURL: c.frontURL, FrontPassword: c.frontPassword, WorkerMaster: c.workerMaster, Projects: c.projects, PilotURL: c.pilotURL})
	registry, e := notifications.OpenPostgresRegistry(db)
	if e != nil { return e }
	sender := &notifications.Sender{Registry: registry, Relay: &notifications.Relay{Origins: map[string]struct{}{"https://opencode-notify-relay.anomalyco.workers.dev": {}}}}
	handler.EnableNotifications(sender)
	httpServer := &http.Server{Addr: ":8080", Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	scaler := platform.NewScaler(store, c.namespace)
	reconciler := platform.NewReconciler(store, bridge)
	reconciler.PrepareWorktree = handler.PrepareWorktree
	reconciler.ReconcileWork = handler.ReconcileWork
	handler.Nudge = reconciler.Nudge
	errCh := make(chan error, 3)
	go func() { errCh <- httpServer.ListenAndServe() }()
	go func() { errCh <- scaler.Run(ctx) }()
	go func() { errCh <- reconciler.Run(ctx) }()
	go handler.RunPrimaryCatalog(ctx)
	select {
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return httpServer.Shutdown(shutdown)
	case e = <-errCh:
		if errors.Is(e, http.ErrServerClosed) {
			return nil
		}
		return e
	}
}

const defaultIdleGrace = 30 * time.Minute

func parseIdleGrace(value string) (time.Duration, error) {
	if value == "" {
		return defaultIdleGrace, nil
	}
	grace, err := time.ParseDuration(value)
	if err != nil || grace <= 0 || grace%time.Second != 0 || grace/time.Second > math.MaxInt32 {
		return 0, errors.New("OPENCODE_IDLE_GRACE must be a positive duration in whole seconds within KEDA's int32 range")
	}
	return grace, nil
}

