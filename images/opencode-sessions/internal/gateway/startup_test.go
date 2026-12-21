package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
)

func TestStartupStreamReportsColdStartAndReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w := httptest.NewRecorder()
		const id = "ses_starting"
		var mu sync.Mutex
		current := sessionStartupStatus(id, session.SessionStartup{SessionState: "creating", RootState: "active", RootPhase: "preparing", OperationState: "queued"})
		done := make(chan struct{})
		go func() {
			defer close(done)
			streamStartup(w, ctx, current, func(context.Context) (startupStatus, error) {
				mu.Lock()
				defer mu.Unlock()
				return current, nil
			})
		}()
		synctest.Wait()
		const initial = "event: startup\ndata: {\"sessionID\":\"ses_starting\",\"state\":\"starting\",\"phase\":\"waiting-for-worker\",\"message\":\"Starting container\"}\n\n"
		if w.Header().Get("Content-Type") != "text/event-stream" || !w.Flushed || w.Body.String() != initial {
			t.Fatalf("initial startup stream: headers=%v flushed=%t body=%q", w.Header(), w.Flushed, w.Body.String())
		}
		time.Sleep(15*time.Second - time.Millisecond)
		synctest.Wait()
		if w.Body.String() != initial {
			t.Fatalf("unexpected frames before first heartbeat: %q", w.Body.String())
		}
		time.Sleep(15*time.Second + time.Millisecond)
		synctest.Wait()
		const heartbeat = ": heartbeat\n\n"
		if w.Body.String() != initial+heartbeat+heartbeat {
			t.Fatalf("cold-start heartbeats = %q", w.Body.String())
		}
		mu.Lock()
		current = sessionStartupStatus(id, session.SessionStartup{SessionState: "ready", RootState: "active", RootPhase: "prepared", OperationState: "done", OperationStatus: 200})
		mu.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("stream remained open after durable readiness")
		}
		const ready = "event: startup\ndata: {\"sessionID\":\"ses_starting\",\"state\":\"ready\"}\n\n"
		if !strings.HasSuffix(w.Body.String(), ready) {
			t.Fatalf("ready status was not delivered: %q", w.Body.String())
		}
	})
}

func TestStartupStreamCancellationStopsStatusPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w := httptest.NewRecorder()
		done := make(chan struct{})
		status := startupStatus{SessionID: "ses_pending", State: "starting", Phase: "waiting-for-worker"}
		go func() {
			defer close(done)
			streamStartup(w, ctx, status, func(ctx context.Context) (startupStatus, error) {
				<-ctx.Done()
				return startupStatus{}, ctx.Err()
			})
		}()
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("cancelled request left startup stream open")
		}
	})
}

func TestStartupStatusDoesNotLingerAfterFailure(t *testing.T) {
	cases := []struct {
		record session.SessionStartup
		want   string
	}{
		{session.SessionStartup{SessionState: "creating", RootPhase: "failed"}, "failed"},
		{session.SessionStartup{SessionState: "creating", RootPhase: "prepared", OperationState: "done", OperationStatus: 400}, "failed"},
		{session.SessionStartup{SessionState: "creating", RootPhase: "prepared", OperationState: "uncertain"}, "uncertain"},
		{session.SessionStartup{SessionState: "retired", RootState: "expired"}, "expired"},
		{session.SessionStartup{SessionState: "creating", RootState: "active", RootPhase: "prepared", OperationState: "done", DeletePending: true}, "cancelled"},
	}
	for _, tc := range cases {
		if got := sessionStartupStatus("ses_startup", tc.record); got.State != tc.want {
			t.Errorf("startup status for %+v = %+v, want %s", tc.record, got, tc.want)
		}
	}
}

func TestStartupRouteRequiresGatewayAuthentication(t *testing.T) {
	h := &Handler{cfg: Config{FrontPassword: "secret"}}
	const path = "/api/gateway/session/ses_startup/startup"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET returned %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodPost, path, nil)
	r.SetBasicAuth("opencode", "secret")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("startup POST returned %d with headers %v", w.Code, w.Header())
	}
}

func TestWorkerControlPathsCannotReachNativeProxy(t *testing.T) {
	for _, requestPath := range []string{
		"/init", "/init/", "//init//", "/worker/../init", "/%69nit",
		"/readyz", "/readyz/", "/api/../readyz", "/%72eadyz",
		"/bind", "/bind/", "/%62ind", "/api/../bind",
	} {
		if !isWorkerControlPath(requestPath) {
			t.Errorf("control path %q was not blocked", requestPath)
		}
	}
	for _, requestPath := range []string{"/api/init", "/api/readyz", "/api/session/ses_one", "/api/bind"} {
		if isWorkerControlPath(requestPath) {
			t.Errorf("unrelated path %q was blocked", requestPath)
		}
	}
	for _, target := range []string{"/%69nit?location[directory]=/workspace/project", "/%72eadyz?directory=/workspace/project", "/%62ind?directory=/workspace/project"} {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		if !isWorkerControlPath(r.URL.EscapedPath()) {
			t.Errorf("control path with query %q was not blocked", target)
		}
	}
}

func TestWorkerEventAttachmentSkipsResolutionUntilStreamExit(t *testing.T) {
	root := session.Root{ID: "root-1", Generation: "generation-1"}
	seen := map[string]eventAttachment{}
	resolutions := 0
	attach := func() {
		if eventWorkerNeedsResolution(root, seen) {
			resolutions++
			seen[root.ID] = eventAttachment{generation: root.Generation, cancel: func() {}}
		}
	}

	attach()
	attach()
	if resolutions != 1 {
		t.Fatalf("stable attachment resolved %d times, want 1", resolutions)
	}
	if !detachEventWorker(seen, root.ID, root.Generation) {
		t.Fatal("stream exit did not detach the worker")
	}
	attach()
	if resolutions != 2 {
		t.Fatalf("worker was not resolved again after stream exit: %d resolutions", resolutions)
	}
}

func TestDeletePendingCreateEndsStartupStream(t *testing.T) {
	record := session.SessionStartup{
		SessionState: "creating", RootState: "active", RootPhase: "prepared",
		OperationState: "done", OperationStatus: 404, DeletePending: true,
	}
	status := sessionStartupStatus("ses_deleted", record)
	if status.State != "cancelled" {
		t.Fatalf("delete-pending create status = %q, want cancelled", status.State)
	}
	w := httptest.NewRecorder()
	streamStartup(w, context.Background(), status, func(context.Context) (startupStatus, error) {
		t.Fatal("terminal cancellation status started polling")
		return startupStatus{}, nil
	})
	if strings.Contains(w.Body.String(), ": heartbeat") || !strings.Contains(w.Body.String(), `"state":"cancelled"`) {
		t.Fatalf("delete-pending stream did not terminate on cancellation: %q", w.Body.String())
	}
}
